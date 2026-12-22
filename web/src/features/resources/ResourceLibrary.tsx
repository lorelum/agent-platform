import { useEffect, useRef, useState, type ReactNode } from 'react';
import { Link, Navigate, useSearchParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { ApiError, authedFetch, expectNoContent, readJson, type Schemas } from '@/api/client';
import { getSession } from '@/api/auth';
import { useOptionalAssemblyFeedback, type AssemblyKind } from '@/app/AssemblyFeedback';
import { StatusBadge } from '@/components/Badge';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, FeedbackBanner, useToast } from '@/components/Feedback';
import { PasswordInput, SearchInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Field, Loading, PageHeader, PageShell } from '@/components/Layout';
import { ConfirmDialog, Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import type { IconName } from '@/components/Icon';
import { injectionTargets } from '@/api/containers';
import { queryKeys } from '@/api/queryKeys';
import { listNativePlugins, listPluginSources } from '@/features/resources/plugins/api';
import { listResidentAgents } from '@/features/runtime-assets/api';
import { listMCPSources } from '@/features/resources/mcp/api';
import { listInstructions } from '@/features/resources/instructions/api';
import { listSkills } from '@/features/resources/skills/api';
import { InstructionDialog, MCPAgentChoices, MCPSourceDialog, PluginDetailDialog, type MCPAgent } from './ResourceDialogs';
import { SkillIcon } from '@/features/resources/skills/SkillIcon';
import {
  applyPublicVersion,
  getPublicVersion,
  listPublicVersions,
  previewPublicVersion,
  privateResourcePaths,
  publicLabels,
  type PublicKind,
  type PublicVersion,
  type PublicVersionSummary,
} from './public-resources-api';
import { useOperationStatus } from './useInjectionProgress';

type Binding = Schemas['MCPBinding'];

function PublicBindings({
  source,
  value,
  onChange,
}: {
  source: Schemas['MCPSource'];
  value: Binding;
  onChange: (value: Binding) => void;
}) {
  return (
    <>
      {(['env', 'headers'] as const).flatMap((section) =>
        Object.keys(source[section] ?? {}).map((key) => (
          <label className="form-field" key={`${section}:${key}`}>
            <span>
              {section === 'headers' ? '请求头' : '环境变量'} · {key}（个人凭据）
            </span>
            <PasswordInput
              required
              autoComplete="new-password"
              value={value[section]?.[key] ?? ''}
              onChange={(event) => onChange({ ...value, [section]: { ...value[section], [key]: event.target.value } })}
            />
          </label>
        )),
      )}
    </>
  );
}

function bindingComplete(version: PublicVersion, binding: Binding) {
  return (
    !version.mcp ||
    (['env', 'headers'] as const).every((section) =>
      Object.keys(version.mcp?.[section] ?? {}).every(
        (key) => !!binding[section]?.[key]?.trim() && binding[section]?.[key] !== '********',
      ),
    )
  );
}

export function PublicResult({ result }: { result: Schemas['PublicApplyResult'] }) {
  return (
    <div className="card-subtle stack-sm" role="status">
      <div className="row">
        <StatusBadge value={result.status === 'completed' ? 'succeeded' : ['accepted', 'dispatched'].includes(result.status) ? 'applying' : result.status} />
        {result.file ? <span className="muted small">文件同步：{result.file}</span> : null}
        {typeof result.native === 'string' ? <span className="muted small">Agent 生效：{result.native}</span> : null}
        {result.persistence ? <span className="muted small">配置保存：{result.persistence}</span> : null}
        {result.reloadStatus ? <span className="muted small">热重载：{result.reloadStatus}</span> : null}
      </div>
      {result.reason ? <p className="muted small">{result.reason}</p> : null}
      {result.items?.map((item) => (
        <div className="row small" key={item.directory}>
          <span className="mono">{item.directory}</span> · <StatusBadge value={item.status} />
        </div>
      ))}
      {Object.entries(result.delivery ?? {}).map(([agent, status]) => (
        <div className="row small" key={agent}>
          <span>{agent} 文件投递</span> · <StatusBadge value={status} />
        </div>
      ))}
    </div>
  );
}

const resourceIcons: Record<PublicKind, IconName> = { skill: 'skill', mcp: 'mcp', plugin: 'package', instruction: 'instructions' };
const resourceSubtitles: Record<PublicKind, string> = {
  skill: '可复用的工作流与脚本包，安装到环境后 Agent 会按固定步骤协助完成任务。',
  instruction: '全局工作规范（AGENTS.md），告诉 Agent 你的代码风格、工程约定与注意事项。',
  mcp: '为 Agent 接入外部工具与数据源（如文档检索、数据库、浏览器等）。',
  plugin: '为 Codex 或 OMP 安装原生插件与 Hook 扩展能力。',
};
type PublicAction = 'view' | 'copy' | 'apply';

export function SharedRecommendations({ kind }: { kind: PublicKind }) {
  const [, setParams] = useSearchParams();
  const query = useQuery({
    queryKey: ['public-resources', kind],
    queryFn: () => listPublicVersions(kind),
    retry: false,
  });
  const items = (query.data?.items ?? []).filter((item) => item.current && !item.withdrawn).slice(0, 4);
  if (items.length === 0) return null;

  function openShared(versionId?: string, action?: PublicAction) {
    setParams((current) => {
      const next = new URLSearchParams(current);
      next.set('view', 'shared');
      next.delete('tab');
      if (versionId) next.set('version', versionId);
      else next.delete('version');
      if (action) next.set('action', action);
      else next.delete('action');
      return next;
    });
  }

  return (
    <section className="shared-recommend-section stack-sm" aria-label="团队共享推荐">
      <div className="row-between">
        <span className="field-label">团队共享 · 开箱即用</span>
        <button type="button" className="btn btn-ghost btn-small" onClick={() => openShared()}>
          浏览全部 <Icon name="arrow-right" size={13} />
        </button>
      </div>
      <div className="shared-recommend-grid">
        {items.map((item) => (
          <article className="card card-compact shared-recommend-card" key={item.id}>
            <div className="row" style={{ gap: 10, minWidth: 0, flex: 1, flexWrap: 'nowrap' }}>
              <span className="skill-icon-badge" style={{ width: 32, height: 32, flexShrink: 0 }}>
                <Icon name={resourceIcons[kind]} size={15} />
              </span>
              <div className="stack-sm" style={{ gap: 2, minWidth: 0 }}>
                <strong className="truncate">{item.name}</strong>
                <span className="muted small truncate">
                  {item.author} · v{item.version}
                </span>
              </div>
            </div>
            <div className="row" style={{ gap: 4, flexShrink: 0 }}>
              <button
                type="button"
                className="btn btn-ghost btn-small"
                onClick={() => openShared(item.id, 'copy')}
              >
                复制
              </button>
              {kind === 'skill' ? (
                <button
                  type="button"
                  className="btn btn-small"
                  onClick={() => openShared(item.id, 'view')}
                >
                  查看
                </button>
              ) : (
                <button
                  type="button"
                  className="btn btn-small"
                  onClick={() => openShared(item.id, 'apply')}
                >
                  应用
                </button>
              )}
            </div>
          </article>
        ))}
      </div>
    </section>
  );
}

export interface WorkspaceRefresh {
  onRefresh: () => void;
  refreshing?: boolean;
  disabled?: boolean;
  label: string;
}

export function ResourceWorkspace({
  kind,
  actions,
  refresh,
  children,
}: {
  kind: PublicKind;
  actions: ReactNode;
  refresh?: WorkspaceRefresh;
  children: ReactNode;
}) {
  const [params, setParams] = useSearchParams();
  const shared = params.get('view') === 'shared';
  const templates = kind === 'skill' && !shared && params.get('tab') === 'templates';
  const [publishing, setPublishing] = useState(false);
  const [refreshingShared, setRefreshingShared] = useState(false);
  const client = useQueryClient();
  const session = useQuery({ queryKey: ['session'], queryFn: getSession, staleTime: Infinity });
  const canManage = session.data?.admin === true;

  function change(view: 'mine' | 'shared' | 'templates') {
    setParams((current) => {
      const next = new URLSearchParams(current);
      next.delete('version');
      next.delete('action');
      next.delete('tab');
      next.delete('highlight');
      if (view === 'shared') next.set('view', 'shared'); else next.delete('view');
      if (view === 'templates') next.set('tab', 'templates');
      if (view === 'mine' && kind === 'skill') next.set('tab', 'content');
      return next;
    });
  }

  async function refreshShared() {
    if (refreshingShared) return;
    setRefreshingShared(true);
    try {
      await client.refetchQueries({ queryKey: ['public-resources', kind] });
    } finally {
      setRefreshingShared(false);
    }
  }

  return (
    <PageShell>
      <PageHeader
        title={publicLabels[kind]}
        subtitle={resourceSubtitles[kind]}
        actions={
          shared ? (
            <>
              <button
                type="button"
                className="btn btn-ghost btn-icon-only btn-refresh"
                aria-label="刷新共享资源"
                title="刷新共享资源"
                disabled={refreshingShared}
                onClick={() => void refreshShared()}
              >
                <Icon name="refresh" size={14} className={refreshingShared ? 'spin' : undefined} />
              </button>
              {canManage ? (
                <button type="button" className="btn btn-primary" onClick={() => setPublishing(true)}>
                  <Icon name="upload" size={15} />发布 / 更新资源
                </button>
              ) : null}
            </>
          ) : (
            <>
              {refresh ? (
                <button
                  type="button"
                  className="btn btn-ghost btn-icon-only btn-refresh"
                  aria-label={refresh.label}
                  title={refresh.label}
                  disabled={refresh.disabled ?? refresh.refreshing}
                  onClick={refresh.onRefresh}
                >
                  <Icon name="refresh" size={14} className={refresh.refreshing ? 'spin' : undefined} />
                </button>
              ) : null}
              {actions}
            </>
          )
        }
      />
      <nav className="tabs" aria-label={`${publicLabels[kind]}资源视图`}>
        <button type="button" className={`tab${!shared && !templates ? ' active' : ''}`} aria-current={!shared && !templates ? 'page' : undefined} onClick={() => change('mine')}>
          我的{publicLabels[kind]}
        </button>
        {kind === 'skill' ? (
          <button type="button" className={`tab${templates ? ' active' : ''}`} aria-current={templates ? 'page' : undefined} onClick={() => change('templates')}>
            组合模板
          </button>
        ) : null}
        <button type="button" className={`tab${shared ? ' active' : ''}`} aria-current={shared ? 'page' : undefined} onClick={() => change('shared')}>
          团队共享
        </button>
      </nav>
      {shared ? <SharedResources kind={kind} canManage={canManage} userId={session.data?.id ?? null} /> : <div className="stack">{children}</div>}
      {canManage && publishing ? (
        <PublishDialog
          kind={kind}
          onClose={() => setPublishing(false)}
          onPublished={() => {
            setPublishing(false);
            void client.invalidateQueries({ queryKey: ['public-resources'] });
            void client.invalidateQueries({ queryKey: ['public-publish-choices', kind] });
            setParams((current) => {
              const next = new URLSearchParams(current);
              next.set('view', 'shared');
              next.delete('version');
              next.delete('action');
              next.delete('tab');
              return next;
            });
          }}
        />
      ) : null}
    </PageShell>
  );
}

const SHARED_GUIDE_DISMISSED_PREFIX = 'ap-shared-guide-dismissed';

function readSharedGuideDismissed(storageKey: string | null): boolean {
  if (!storageKey) return false;
  try {
    return window.localStorage.getItem(storageKey) === '1';
  } catch {
    return false;
  }
}

function SharedUsageGuide({
  kind,
  userId,
  highlightedName,
  onClearHighlight,
}: {
  kind: PublicKind;
  userId: string | null;
  highlightedName: string | null;
  onClearHighlight: () => void;
}) {
  const storageKey = userId ? `${SHARED_GUIDE_DISMISSED_PREFIX}:${userId}` : null;
  const [dismissed, setDismissed] = useState(() => readSharedGuideDismissed(storageKey));

  useEffect(() => {
    setDismissed(readSharedGuideDismissed(storageKey));
  }, [storageKey]);

  if (dismissed && !highlightedName) return null;

  function dismissGuide() {
    setDismissed(true);
    if (!storageKey) return;
    try {
      window.localStorage.setItem(storageKey, '1');
    } catch {
      // ignore storage unavailability
    }
  }

  return (
    <section className="shared-usage-guide" aria-label="团队共享操作指引">
      <div className="shared-usage-guide-head">
        <div className="row" style={{ gap: 8 }}>
          <Icon name="info" size={15} className="shared-usage-guide-icon" />
          <strong className="small">
            {highlightedName
              ? `已为你定位「${highlightedName}」— 试试下面这些操作`
              : `如何使用团队共享${publicLabels[kind]}`}
          </strong>
        </div>
        <div className="row" style={{ gap: 4 }}>
          {highlightedName ? (
            <button type="button" className="btn btn-ghost btn-small" onClick={onClearHighlight}>
              清除定位
            </button>
          ) : (
            <button type="button" className="btn btn-ghost btn-small" onClick={dismissGuide}>
              收起提示
            </button>
          )}
        </div>
      </div>
      <div className="shared-usage-guide-items">
        <span className="shared-usage-guide-item">
          <span className="chip">点击名称</span>
          <span className="muted small">查看完整内容与配置说明</span>
        </span>
        <span className="shared-usage-guide-item">
          <span className="chip">复制</span>
          <span className="muted small">保存到「我的{publicLabels[kind]}」，便于后续编辑或复用</span>
        </span>
        {kind === 'skill' ? (
          <span className="shared-usage-guide-item">
            <span className="chip">注入环境</span>
            <span className="muted small">先点「复制」保存到个人库，再在「组合模板」中一键注入环境</span>
          </span>
        ) : (
          <span className="shared-usage-guide-item">
            <span className="chip">选用</span>
            <span className="muted small">直接配置到正在运行的常驻环境中</span>
          </span>
        )}
      </div>
    </section>
  );
}

function SharedResources({ kind, canManage, userId }: { kind: PublicKind; canManage: boolean; userId: string | null }) {
  const toast = useToast();
  const client = useQueryClient();
  const versions = useQuery({ queryKey: ['public-resources', kind], queryFn: () => listPublicVersions(kind) });
  const [params, setParams] = useSearchParams();
  const [keyword, setKeyword] = useState('');
  const [withdrawingId, setWithdrawingId] = useState<string | null>(null);
  const [confirmWithdraw, setConfirmWithdraw] = useState<PublicVersionSummary | null>(null);
  const [withdrawError, setWithdrawError] = useState<unknown>(null);
  const id = params.get('version');
  const highlightId = params.get('highlight');
  const action = params.get('action');
  const mode: PublicAction = action === 'copy' || (action === 'apply' && kind !== 'skill') ? action : 'view';
  const needle = keyword.trim().toLowerCase();
  const published = (versions.data?.items ?? []).filter((version) => !version.withdrawn);
  const items = published.filter((version) => version.name.toLowerCase().includes(needle));
  const highlightedItem = highlightId ? published.find((version) => version.id === highlightId) ?? null : null;

  useEffect(() => {
    if (!highlightId || !highlightedItem) return;
    const node = document.getElementById(`shared-entry-${highlightId}`);
    node?.scrollIntoView?.({ behavior: 'smooth', block: 'center' });
  }, [highlightId, highlightedItem]);

  function clearHighlight() {
    setParams(
      (current) => {
        const next = new URLSearchParams(current);
        next.delete('highlight');
        return next;
      },
      { replace: true },
    );
  }

  function show(version: PublicVersionSummary, nextAction: PublicAction) {
    setParams((current) => {
      const next = new URLSearchParams(current);
      next.set('version', version.id);
      if (nextAction === 'view') next.delete('action');
      else next.set('action', nextAction);
      return next;
    });
  }

  async function withdraw(version: PublicVersionSummary) {
    if (withdrawingId) return;
    setWithdrawingId(version.id);
    setWithdrawError(null);
    try {
      await expectNoContent(
        await authedFetch(`/v1/public-resources/${encodeURIComponent(version.id)}/withdraw`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: '{}',
        }),
      );
      setConfirmWithdraw(null);
      toast.success(`已下架「${version.name}」`);
      await client.invalidateQueries({ queryKey: ['public-resources'] });
    } catch (err) {
      setWithdrawError(err);
    } finally {
      setWithdrawingId(null);
    }
  }

  function entry(version: PublicVersionSummary) {
    return (
      <SharedResourceEntry
        key={version.resourceId}
        version={version}
        highlighted={Boolean(highlightId && version.id === highlightId)}
        maintain={canManage}
        withdrawingId={withdrawingId}
        onAction={show}
        onWithdraw={(target) => {
          setWithdrawError(null);
          setConfirmWithdraw(target);
        }}
      />
    );
  }

  return (
    <div className="stack">
      {published.length > 0 ? (
        <SharedUsageGuide
          kind={kind}
          userId={userId}
          highlightedName={highlightedItem?.name ?? null}
          onClearHighlight={clearHighlight}
        />
      ) : null}
      {published.length > 0 || keyword.trim() !== '' ? (
        <div className="page-toolbar">
          <div className="toolbar-group">
            <SearchInput
              value={keyword}
              onChange={setKeyword}
              placeholder="搜索名称"
              ariaLabel={`搜索共享${publicLabels[kind]}`}
            />
          </div>
        </div>
      ) : null}
      <ErrorBanner error={versions.error ?? (!confirmWithdraw ? withdrawError : null)} />
      {versions.isPending ? (
        <Loading />
      ) : versions.isError && !versions.data ? null : !items.length ? (
        <EmptyState icon={published.length ? 'search' : resourceIcons[kind]}>
          <h3>{published.length ? '没有匹配的资源' : `暂无共享${publicLabels[kind]}`}</h3>
          {!published.length ? (
            <p>管理员发布团队共享资源后，成员可在此一键保存到个人库或配置到常驻环境。</p>
          ) : null}
        </EmptyState>
      ) : kind === 'skill' ? (
        <div className="card-grid">{items.map(entry)}</div>
      ) : (
        <div className="table-wrap">
          <table className="table">
            <thead>
              <tr>
                <th>名称</th>
                {kind === 'mcp' ? (
                  <>
                    <th>连接方式</th>
                    <th>状态</th>
                  </>
                ) : kind === 'plugin' ? (
                  <>
                    <th>Agent</th>
                    <th>来源</th>
                    <th>库快照版本</th>
                  </>
                ) : (
                  <th>Agent</th>
                )}
                <th>发布</th>
                <th className="col-actions" aria-label="操作" />
              </tr>
            </thead>
            <tbody>{items.map(entry)}</tbody>
          </table>
        </div>
      )}
      {id && !confirmWithdraw ? (
        <PublicVersionDialog
          key={`${id}:${mode}`}
          id={id}
          mode={mode}
          onClose={() =>
            setParams((current) => {
              const next = new URLSearchParams(current);
              next.delete('version');
              next.delete('action');
              return next;
            })
          }
        />
      ) : null}
      {confirmWithdraw ? (
        <ConfirmDialog
          title={`下架「${confirmWithdraw.name}」？`}
          description="下架后团队成员将无法再复制或新选用此资源，已复制的私人副本不受影响。"
          confirmLabel="确认下架"
          busyLabel="下架中…"
          tone="danger"
          busy={withdrawingId === confirmWithdraw.id}
          error={withdrawError}
          onCancel={() => {
            if (!withdrawingId) {
              setConfirmWithdraw(null);
              setWithdrawError(null);
            }
          }}
          onConfirm={() => void withdraw(confirmWithdraw)}
        />
      ) : null}
    </div>
  );
}

function SharedResourceEntry({
  version,
  highlighted = false,
  maintain,
  withdrawingId,
  onAction,
  onWithdraw,
}: {
  version: PublicVersionSummary;
  highlighted?: boolean;
  maintain: boolean;
  withdrawingId: string | null;
  onAction: (version: PublicVersionSummary, action: PublicAction) => void;
  onWithdraw: (version: PublicVersionSummary) => void | Promise<void>;
}) {
  const [params] = useSearchParams();
  const published = new Date(version.publishedAt);
  const actions = (
    <div className="table-actions">
      <button
        type="button"
        className="btn btn-ghost btn-small"
        title="保存到我的资源库，便于后续编辑或复用"
        onClick={() => onAction(version, 'copy')}
      >
        <Icon name="copy" size={14} />复制
      </button>
      {version.kind !== 'skill' ? (
        <button
          type="button"
          className="btn btn-ghost btn-small"
          title="直接配置到运行中的常驻环境"
          onClick={() => onAction(version, 'apply')}
        >
          <Icon name="upload" size={14} />选用
        </button>
      ) : null}
      {maintain ? (
        <ActionButton
          label="下架"
          busyLabel="下架中…"
          icon="download"
          ariaLabel={`下架 ${version.name}`}
          busy={withdrawingId === version.id}
          disabled={withdrawingId !== null}
          onClick={() => onWithdraw(version)}
        />
      ) : null}
    </div>
  );

  if (version.kind === 'skill') {
    return (
      <article
        id={`shared-entry-${version.id}`}
        className={`card card-compact stack-sm${highlighted ? ' shared-entry-highlighted' : ''}`}
      >
        <div className="skill-card-head">
          <Link
            className="skill-card-title"
            title="点击查看 Skill 详情与文件"
            to={`/skills/${encodeURIComponent(version.id)}?view=shared${params.get('scope') === 'management' ? '&scope=management' : ''}`}
          >
            <SkillIcon name={version.name} />
            <strong style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{version.name}</strong>
            {highlighted ? <span className="chip chip-signal">已定位</span> : null}
          </Link>
          <div className="skill-card-actions">
            <button
              type="button"
              className="btn btn-ghost btn-small"
              title="保存到我的 Skill 库，便于后续在组合模板中注入环境"
              onClick={() => onAction(version, 'copy')}
            >
              <Icon name="copy" size={14} />复制
            </button>
            {maintain ? (
              <ActionButton
                label="下架"
                busyLabel="下架中…"
                icon="download"
                ariaLabel={`下架 ${version.name}`}
                busy={withdrawingId === version.id}
                disabled={withdrawingId !== null}
                onClick={() => onWithdraw(version)}
              />
            ) : null}
          </div>
        </div>
        {version.sourceLabel ? (
          <div className="row muted small">
            <span role="img" aria-label={version.sourceKind === 'github' ? 'GitHub' : '本地'}>
              <Icon name={version.sourceKind === 'github' ? 'globe' : 'folder'} size={14} />
            </span>
            {version.sourceKind === 'github' ? (
              <a
                className="mono"
                href={version.sourceLabel.startsWith('https://github.com/') ? version.sourceLabel : `https://github.com/${version.sourceLabel}`}
                target="_blank"
                rel="noreferrer"
              >
                {version.sourceLabel.replace(/^https:\/\/github.com\//, '')}
              </a>
            ) : (
              <span className="mono">{version.sourceLabel}</span>
            )}
          </div>
        ) : null}
        <div className="row muted small">
          <span>{version.author}</span>
          <span className="chip mono">v{version.version}</span>
          <time dateTime={version.publishedAt} title={published.toLocaleString()}>{published.toLocaleDateString()}</time>
        </div>
      </article>
    );
  }

  const name = (
    <button
      type="button"
      title="点击查看资源详情"
      onClick={() => onAction(version, 'view')}
      style={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start', gap: 2, padding: 0, border: 0, background: 'transparent', textAlign: 'left' }}
    >
      <span className="row" style={{ gap: 6 }}>
        <strong>{version.name}</strong>
        {highlighted ? <span className="chip chip-signal">已定位</span> : null}
      </span>
      <span className="muted small">{version.author}</span>
    </button>
  );

  return (
    <tr
      id={`shared-entry-${version.id}`}
      className={highlighted ? 'shared-row-highlighted' : undefined}
    >
      <td>
        {version.kind === 'plugin' ? (
          <div className="row" style={{ gap: 10 }}>
            <span className="skill-icon-badge"><Icon name="package" size={16} /></span>
            {name}
          </div>
        ) : name}
      </td>
      {version.kind === 'mcp' ? (
        <>
          <td>{version.transport ? <span className="chip">{version.transport === 'stdio' ? 'stdio' : 'Streamable HTTP'}</span> : null}</td>
          <td className={version.enabled ? undefined : 'muted'}>{version.enabled === undefined ? null : version.enabled ? '启用' : '停用'}</td>
        </>
      ) : (
        <>
          <td>{version.agent ? <span className="chip">{version.agent === 'omp' ? 'OMP' : 'Codex'}</span> : null}</td>
          {version.kind === 'plugin' ? (
            <>
              <td className="muted small">{version.sourceLabel}</td>
              <td>{version.pluginVersion ? <span className="chip mono">{version.pluginVersion}</span> : null}</td>
            </>
          ) : null}
        </>
      )}
      <td>
        <div className="row">
          <span className="chip mono">v{version.version}</span>
          <time className="muted small" dateTime={version.publishedAt} title={published.toLocaleString()}>{published.toLocaleDateString()}</time>
        </div>
      </td>
      <td className="col-actions">{actions}</td>
    </tr>
  );
}

type Choice = { key: string; name: string; sourceId: string; revision: number; plugin?: string };

function PublishDialog({
  kind,
  onClose,
  onPublished,
}: {
  kind: PublicKind;
  onClose: () => void;
  onPublished: () => void;
}) {
  const toast = useToast();
  const [selected, setSelected] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const choices = useQuery({
    queryKey: ['public-publish-choices', kind],
    queryFn: async (): Promise<Choice[]> => {
      if (kind === 'plugin') {
        const pluginAgents = (await listResidentAgents()).filter((item) => item.capabilities.plugins);
        const sources = await Promise.all(pluginAgents.map((item) => listPluginSources(item.id)));
        return sources.flatMap((list) =>
          list.items.flatMap((source) =>
            (source.plugins ?? []).map((plugin) => ({
              key: `${source.id}:${plugin.name}`,
              name: `${source.agent} · ${plugin.name}`,
              sourceId: source.id,
              revision: source.revision,
              plugin: plugin.name,
            })),
          ),
        );
      }
      if (kind === 'mcp')
        return (await listMCPSources()).items.flatMap((item) => item.id
          ? [{ key: item.id, sourceId: item.id, name: item.name, revision: item.revision ?? 0 }]
          : []);
      const { items } = kind === 'skill' ? await listSkills() : await listInstructions();
      return items.map((item) => ({ key: item.id, sourceId: item.id, name: item.name, revision: item.revision }));
    },
  });
  const source = choices.data?.find((choice) => choice.key === selected);
  return (
    <Dialog title={`发布${publicLabels[kind]}`} size="compact" onDismiss={onClose} dismissDisabled={busy}>
      <div className="stack">
        <SelectMenu
          ariaLabel="选择发布资源"
          value={selected}
          onChange={setSelected}
          disabled={busy || choices.isPending}
          options={(choices.data ?? []).map((choice) => ({
            value: choice.key,
            label: choice.name,
            note: `私人修订 ${choice.revision}`,
          }))}
        />
        <ErrorBanner error={error ?? choices.error} />
        <div className="dialog-actions">
          <button type="button" className="btn" disabled={busy} onClick={onClose}>
            取消
          </button>
          <button
            type="button"
            className="btn btn-primary"
            disabled={busy || !source}
            onClick={async () => {
              if (!source) return;
              setBusy(true);
              setError(null);
              try {
                await readJson<PublicVersion>(
                  await authedFetch('/v1/public-resources', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                      kind,
                      sourceId: source.sourceId,
                      revision: source.revision,
                      plugin: source.plugin,
                    } satisfies Schemas['PublicPublish']),
                  }),
                );
                toast.success(`已发布${publicLabels[kind]}「${source.name}」`);
                onPublished();
              } catch (err) {
                setError(err);
              } finally {
                setBusy(false);
              }
            }}
          >
            确认发布
          </button>
        </div>
      </div>
    </Dialog>
  );
}

function PublicVersionDialog({
  id,
  mode: requestedMode = 'view',
  onClose,
}: {
  id: string;
  mode?: PublicAction;
  onClose: () => void;
}) {
  const version = useQuery({ queryKey: ['public-version', id], queryFn: () => getPublicVersion(id) });
  const [params] = useSearchParams();
  const [busy, setBusy] = useState(false);
  const v = version.data;
  const mode = requestedMode === 'apply' && v?.kind === 'skill' ? 'view' : requestedMode;
  const titles = { view: '', copy: '复制 · ', apply: '选用 · ' };
  const unavailable = v && mode !== 'view' && (v.withdrawn || !v.current);

  if (mode === 'view' && v) {
    if (v.skill) return <Navigate to={`/skills/${encodeURIComponent(v.id)}?view=shared${params.get('scope') === 'management' ? '&scope=management' : ''}`} replace />;
    if (v.instruction) return <InstructionDialog value={v.instruction} onClose={onClose} />;
    if (v.mcp) return <MCPSourceDialog source={v.mcp} onClose={onClose} />;
    if (v.plugin?.plugins[0]) return <PluginDetailDialog source={v.plugin} plugin={v.plugin.plugins[0]} onClose={onClose} />;
  }

  return (
    <Dialog title={`${titles[mode]}${v?.name ?? '资源'}`} onDismiss={onClose} dismissDisabled={busy}>
      <ErrorBanner error={unavailable ? '资源已更新或下架' : version.error ?? (v && mode === 'view' ? '资源详情不完整' : null)} />
      {v && !unavailable && mode !== 'view' ? (
        mode === 'copy' ? (
          <CopyPublic version={v} onBusy={setBusy} />
        ) : (
          <ApplyPublic version={v} onBusy={setBusy} />
        )
      ) : version.isPending ? (
        <Loading />
      ) : null}
    </Dialog>
  );
}

const replacedContent: Record<PublicKind, string> = {
  mcp: '连接方式、地址或命令、参数、启用状态和认证字段',
  plugin: '市场或包来源与 Plugin 定义',
  skill: '目录、完整文件及权限',
  instruction: '指令内容与目标 Agent',
};
const copyQueryKeys: Record<PublicKind, string[]> = {
  mcp: ['mcp-sources'], plugin: ['plugin-sources'], skill: ['skills', 'skill', 'skill-templates'], instruction: ['instructions'],
};

export function PublicCopyUpdate({
  kind,
  id,
  name,
  copyStatus,
}: {
  kind: PublicKind;
  id: string;
  name: string;
  copyStatus?: Schemas['PublicCopyStatus'];
}) {
  const [open, setOpen] = useState(false);
  if (!copyStatus?.updateAvailable && !open) return null;
  return (
    <>
      {copyStatus?.updateAvailable ? (
        <button type="button" className="btn btn-ghost btn-small" aria-label={`更新 · ${name}`} onClick={() => setOpen(true)}>
          <Icon name="refresh" size={14} />更新
        </button>
      ) : null}
      {open ? <PublicCopyUpdateDialog kind={kind} id={id} name={name} open={open} onClose={() => setOpen(false)} /> : null}
    </>
  );
}

function PublicCopyUpdateDialog({
  kind,
  id,
  name,
  open,
  onClose,
}: {
  kind: PublicKind;
  id: string;
  name: string;
  open: boolean;
  onClose: () => void;
}) {
  const toast = useToast();
  const client = useQueryClient();
  const path = `/v1/public-copies/${kind}/${encodeURIComponent(id)}`;
  const [binding, setBinding] = useState<Binding>({});
  const [busy, setBusy] = useState(false);
  const [updated, setUpdated] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const check = useQuery({
    queryKey: ['public-copy', kind, id],
    queryFn: async () => readJson<Schemas['PublicCopy']>(await authedFetch(path)),
    enabled: open && !updated,
    gcTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
  const state = check.data;
  const next = state?.update;

  useEffect(() => {
    if (!open || updated || check.isFetching || check.isError || !state || next) return;
    void Promise.all(copyQueryKeys[kind].map((key) => client.invalidateQueries({ queryKey: [key] })));
  }, [check.isError, check.isFetching, client, kind, next, open, state, updated]);

  async function apply() {
    if (!state || !next || busy || !bindingComplete(next, binding)) return;
    setBusy(true);
    setError(null);
    try {
      await expectNoContent(await authedFetch(path, {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ revision: state.revision, versionId: next.id, confirmed: true, binding }),
      }));
      setBinding({});
      setUpdated(true);
      toast.success(`已更新私人副本「${name}」`);
      await Promise.all(copyQueryKeys[kind].map((key) => client.invalidateQueries({ queryKey: [key] })));
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog title={`更新私人副本 · ${name}`} onDismiss={onClose} dismissDisabled={busy}>
      <div className="stack">
        <ErrorBanner error={error ?? (updated ? null : check.error)} />
        {updated ? (
          <FeedbackBanner tone="success">私人副本已更新，环境未变更。</FeedbackBanner>
        ) : check.isFetching ? (
          <Loading />
        ) : check.isError ? null : next ? (
          <>
            <div className="kv-grid">
              <Field label="公共版本">v{state?.appliedVersion} → v{next.version}</Field>
              <Field label="将替换">{replacedContent[kind]}</Field>
            </div>
            {next.instruction ? <FeedbackBanner tone="info">{next.instruction.content}</FeedbackBanner> : null}
            {next.mcp ? (
              <>
                <Field label="新版连接"><span className="mono">{next.mcp.url ?? next.mcp.command}</span></Field>
                <PublicBindings source={next.mcp} value={binding} onChange={setBinding} />
              </>
            ) : null}
            {next.plugin ? <Field label="新版来源"><span className="mono">{next.plugin.url}</span></Field> : null}
            {next.files?.length ? <Field label="新版文件">{next.files.map((file) => file.path).join('、')}</Field> : null}
          </>
        ) : state ? (
          <FeedbackBanner tone="info">当前已是最新版本，或新版公共资源已下架。</FeedbackBanner>
        ) : null}
        <div className="dialog-actions">
          <button type="button" className="btn" disabled={busy} onClick={onClose}>关闭</button>
          {!updated && next && !check.isFetching && !check.isError ? (
            <button type="button" className="btn btn-primary" disabled={busy || !bindingComplete(next, binding)} onClick={() => void apply()}>
              {busy ? '更新中…' : '确认覆盖并更新'}
            </button>
          ) : null}
        </div>
      </div>
    </Dialog>
  );
}

function CopyPublic({ version, onBusy }: { version: PublicVersion; onBusy: (busy: boolean) => void }) {
  const toast = useToast();
  const [name, setName] = useState(version.name);
  const [binding, setBinding] = useState<Binding>({});
  const [result, setResult] = useState<{ id: string } | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const client = useQueryClient();
  return (
    <fieldset className="stack" disabled={busy || !!result} style={{ border: 0, margin: 0, padding: 0 }}>
      <legend className="field-label" style={{ marginBottom: 8 }}>独立私人副本</legend>
      {version.plugin ? (
        <Field label="原生名称">{name}</Field>
      ) : (
        <label className="form-field">
          <span>名称</span>
          <input value={name} onChange={(event) => setName(event.target.value)} />
        </label>
      )}
      {version.mcp ? <PublicBindings source={version.mcp} value={binding} onChange={setBinding} /> : null}
      <ErrorBanner error={error} />
      {result ? (
        <FeedbackBanner tone="success">
          <Link to={privateResourcePaths[version.kind]}>{name} · 已复制</Link>
        </FeedbackBanner>
      ) : (
        <div className="dialog-actions">
          <button
            type="button"
            className="btn btn-primary"
            disabled={!name.trim() || !bindingComplete(version, binding)}
            onClick={async () => {
              setBusy(true);
              onBusy(true);
              setError(null);
              try {
                setResult(
                  await readJson<{ id: string }>(
                    await authedFetch(`/v1/public-resources/${version.id}/copy`, {
                      method: 'POST',
                      headers: { 'Content-Type': 'application/json' },
                      body: JSON.stringify({ name, binding }),
                    }),
                  ),
                );
                toast.success(`已复制「${name}」`);
                void client.invalidateQueries({
                  predicate: (query) =>
                    ['skills', 'instructions', 'mcp-sources', 'plugin-sources'].includes(String(query.queryKey[0])),
                });
              } catch (err) {
                setError(err);
              } finally {
                setBusy(false);
                onBusy(false);
              }
            }}
          >
            <Icon name="copy" size={14} />确认复制
          </button>
        </div>
      )}
    </fieldset>
  );
}

const publicAssemblyKind: Record<PublicKind, AssemblyKind> = {
  skill: 'skills',
  instruction: 'instructions',
  mcp: 'mcp',
  plugin: 'plugins',
};

function ApplyPublic({
  version,
  onBusy,
}: {
  version: PublicVersion;
  onBusy: (busy: boolean) => void;
}) {
  const toast = useToast();
  const feedback = useOptionalAssemblyFeedback();
  const [params] = useSearchParams();
  const environments = useQuery(injectionTargets);
  const [selected, setSelected] = useState('');
  const [checked, setChecked] = useState<MCPAgent[]>([]);
  const [binding, setBinding] = useState<Binding>({});
  const [receipt, setReceipt] = useState<{ value: Schemas['PublicApplyResult']; startedAt: number } | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const writing = useRef(false);
  const client = useQueryClient();
  const plugin = version.plugin;
  const pluginInventoryKey = ['native-plugins', selected, plugin?.agent];
  const native = useQuery({
    queryKey: pluginInventoryKey,
    queryFn: () => listNativePlugins(selected, plugin!.agent),
    enabled: !!plugin && !!receipt,
    refetchOnWindowFocus: false,
  });
  const needAgentsMetadata = Boolean(version.mcp || version.instruction || version.plugin);
  const residentAgentsQuery = useQuery({
    queryKey: queryKeys.runtimeAssets.residentAgents(),
    queryFn: listResidentAgents,
    staleTime: Infinity,
    enabled: needAgentsMetadata,
  });
  const residentAgents = residentAgentsQuery.data ?? [];
  const supportedMCPAgents = residentAgents
    .filter((item) => item.capabilities.mcp)
    .map((item) => item.id);
  const fixedAgent = version.plugin?.agent ?? version.instruction?.agent;
  const fixedAgentSupported =
    !fixedAgent ||
    (residentAgentsQuery.isSuccess &&
      residentAgents.some(
        (item) =>
          item.id === fixedAgent &&
          (version.plugin ? item.capabilities.plugins : item.capabilities.instructions),
      ));
  const loadingTargets = environments.isPending || (needAgentsMetadata && residentAgentsQuery.isPending);
  const targetsError = (needAgentsMetadata ? residentAgentsQuery.error : null) ?? environments.error;
  const targets =
    !loadingTargets && !targetsError && fixedAgentSupported
      ? (environments.data ?? []).filter(
          (item) =>
            item.status === 'running' &&
            (!fixedAgent || item.agents?.includes(fixedAgent)) &&
            (!version.mcp || item.agents?.some((value) => supportedMCPAgents.some((id) => id === value))),
        )
      : [];
  const target = targets.find((item) => item.id === selected);
  const availableAgents = supportedMCPAgents.filter((value) => target?.agents?.includes(value));
  const agents = availableAgents.length === 1 ? availableAgents : availableAgents.filter((value) => checked.includes(value));
  const canApply =
    !!target &&
    (!needAgentsMetadata || residentAgentsQuery.isSuccess) &&
    fixedAgentSupported &&
    (!version.mcp || agents.length > 0) &&
    bindingComplete(version, binding);
  const trackedByFeedback = Boolean(
    feedback &&
      (version.mcp || version.instruction) &&
      receipt?.value.id &&
      ['accepted', 'dispatched', 'unknown'].includes(receipt.value.status),
  );
  const result = useOperationStatus(
    selected,
    trackedByFeedback ? null : version.mcp ? 'mcp' : version.instruction ? 'instructions' : null,
    receipt?.value ?? null,
    receipt?.startedAt ?? 0,
  );
  const request: Schemas['PublicApplyRequest'] = version.mcp ? { agents, reload: true, binding } : { agent: fixedAgent, ...(version.instruction ? { reload: true } : {}) };

  async function apply() {
    if (writing.current || !canApply || receipt) return;
    writing.current = true;
    setBusy(true);
    onBusy(true);
    setError(null);
    let submitting = false;
    try {
      const { confirmation } = await previewPublicVersion(selected, version.id, request);
      submitting = true;
      const value = await applyPublicVersion(selected, version.id, { ...request, confirmation });
      const startedAt = Date.now();
      setReceipt({ value, startedAt });
      setBinding({});
      if (feedback) {
        const label = `应用${publicLabels[version.kind]}「${version.name}」`;
        const shouldTrack =
          Boolean(version.mcp || version.instruction) &&
          Boolean(value.id) &&
          ['accepted', 'dispatched', 'unknown'].includes(value.status);
        if (shouldTrack) {
          feedback.track({
            kind: publicAssemblyKind[version.kind],
            workerId: selected,
            workerName: target?.name ?? selected,
            operationId: value.id!,
            label,
          });
        } else {
          const mapped =
            value.status === 'completed'
              ? 'succeeded'
              : value.status === 'failed'
                ? 'failed'
                : value.status === 'partial'
                  ? 'partial'
                  : 'unknown';
          feedback.report({
            kind: publicAssemblyKind[version.kind],
            workerId: selected,
            workerName: target?.name ?? selected,
            operationId: value.id || `local-pub-${version.kind}-${startedAt}`,
            label,
            outcome: {
              status: mapped,
              reason:
                value.reason ||
                (mapped === 'succeeded' ? `已应用「${version.name}」。` : '应用结果待确认。'),
            },
          });
        }
      } else {
        if (value.status === 'completed') toast.success(`已应用「${version.name}」`);
        else if (value.status === 'failed') toast.error(value.reason || `应用「${version.name}」失败`);
        else if (value.status === 'partial' || value.status === 'unknown') toast.warning(value.reason || '应用结果待确认');
        else toast.info(`已提交「${version.name}」应用请求`);
      }
      if (plugin) void client.invalidateQueries({ queryKey: pluginInventoryKey, exact: true });
      else if (version.mcp) {
        void client.invalidateQueries({ queryKey: ['worker-mcp', selected], refetchType: 'none' });
        void client.invalidateQueries({ queryKey: ['worker-mcp-native', selected], refetchType: 'none' });
      } else if (version.instruction) {
        void client.invalidateQueries({ queryKey: ['worker-instructions', selected], refetchType: 'none' });
      }
    } catch (err) {
      setError(err);
      if (submitting && !(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408)) {
        if (plugin) void client.invalidateQueries({ queryKey: pluginInventoryKey, exact: true });
        const startedAt = Date.now();
        setReceipt({ value: { status: 'unknown', reason: '提交结果未确认，请先查看环境状态' }, startedAt });
        setBinding({});
        if (feedback) {
          feedback.report({
            kind: publicAssemblyKind[version.kind],
            workerId: selected,
            workerName: target?.name ?? selected,
            operationId: `local-pub-${version.kind}-${startedAt}`,
            label: `应用${publicLabels[version.kind]}「${version.name}」`,
            outcome: {
              status: 'unknown',
              reason: '提交结果未确认，请先查看环境状态',
            },
          });
        } else {
          toast.warning('提交结果未确认，请先查看环境状态');
        }
      } else {
        if (!feedback) toast.error(err instanceof Error ? err.message : '应用失败');
      }
    } finally {
      writing.current = false;
      setBusy(false);
      onBusy(false);
    }
  }

  return (
    <fieldset className="stack" disabled={busy} style={{ border: 0, margin: 0, padding: 0 }}>
      <div className="form-field">
        <span className="field-label">目标环境</span>
        <SelectMenu
          ariaLabel="公共资源目标环境"
          value={selected}
          onChange={(value) => { setSelected(value); setChecked([]); setError(null); }}
          disabled={!!result || loadingTargets || Boolean(targetsError) || !targets.length}
          placeholder={
            loadingTargets
              ? '加载环境…'
              : targetsError
                ? '加载失败，请重试'
                : targets.length
                  ? '选择环境'
                  : '没有可用环境'
          }
          searchable
          options={targets.map((item) => ({ value: item.id, label: item.name }))}
        />
      </div>
      {!result && version.mcp ? (
        <>
          <MCPAgentChoices agents={availableAgents} selected={agents} onChange={(value) => { setChecked(value); setError(null); }} disabled={busy} />
          {agents.length > 0 ? <PublicBindings source={version.mcp} value={binding} onChange={setBinding} /> : null}
          {!version.mcp.enabled ? <p className="muted small">将写入停用配置，不会启用此 MCP。</p> : null}
        </>
      ) : null}
      <ErrorBanner error={error ?? native.error ?? targetsError} />
      {!result && needAgentsMetadata && residentAgentsQuery.isError ? (
        <div className="row">
          <button type="button" className="btn btn-small" disabled={busy || residentAgentsQuery.isFetching} onClick={() => void residentAgentsQuery.refetch()}>
            重试加载
          </button>
        </div>
      ) : null}
      {result ? (
        <>
          <PublicResult result={result} />
          {version.plugin ? (
            <div className="card-subtle row-between">
              <Field label="实际安装版本">
                {native.isFetching ? '正在回读…' : native.isSuccess ? native.data.plugins.find((item) => item.id === plugin?.plugins[0]?.id)?.version ?? '未确认' : '未确认'}
              </Field>
              <button
                type="button"
                className="btn btn-ghost btn-icon-only btn-small"
                aria-label="刷新原生安装状态"
                disabled={native.isFetching}
                onClick={() => void native.refetch()}
              >
                <Icon name="refresh" size={14} className={native.isFetching ? 'spin' : undefined} />
              </button>
            </div>
          ) : null}
          {result.status === 'unknown' && receipt?.value.id && ['accepted', 'dispatched'].includes(receipt.value.status) ? (
            <div>
              <button type="button" className="btn btn-small" onClick={() => setReceipt({ ...receipt, startedAt: Date.now() })}>
                回读本次操作
              </button>
            </div>
          ) : null}
          <div className="dialog-actions">
            <Link className="btn" to={`/environments/${selected}?tab=resources&resource=${version.kind}${params.get('scope') === 'management' ? '&scope=management' : ''}`}>
              查看环境
            </Link>
          </div>
        </>
      ) : (
        <div className="dialog-actions">
          <button type="button" className="btn btn-primary" disabled={busy || !canApply} onClick={() => void apply()}>
            <Icon name="upload" size={14} />{busy ? '提交中…' : version.instruction ? '确认注入' : '确认应用'}
          </button>
        </div>
      )}
    </fieldset>
  );
}
