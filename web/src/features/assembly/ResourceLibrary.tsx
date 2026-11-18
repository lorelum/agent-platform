import { useRef, useState, type ReactNode } from 'react';
import { Link, Navigate, useSearchParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { ApiError, authedFetch, expectNoContent, readJson, type Schemas } from '../../api/client';
import { getSession } from '../../shared/auth';
import {
  Dialog,
  EmptyState,
  ErrorBanner,
  Field,
  Loading,
  PasswordInput,
  Icon,
  SelectMenu,
  StatusBadge,
} from '../../shared/ui';
import { listAllContainers } from '../environments/api';
import { listNativePlugins } from './plugins-api';
import { InstructionDialog, MCPSourceDialog, PluginDetailDialog } from './ResourceDialogs';
import { FolderOpen, GithubLogo } from '@phosphor-icons/react';
import { SkillIcon } from './SkillIcon';
import type { IconName } from '../../shared/ui';
import {
  acceptedPublicResources,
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
import './config-pages.css';
import './skills.css';

type Binding = Schemas['MCPBinding'];
export function PublicBindings({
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
              {section} · {key}（个人绑定）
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
    <div className="stack" role="status">
      <div className="resource-actions">
        <StatusBadge value={result.status} />
        {result.file ? <span>文件：{result.file}</span> : null}
        {typeof result.native === 'string' ? <span>原生操作：{result.native}</span> : null}
        {result.persistence ? <span>持久化：{result.persistence}</span> : null}
        {result.reloadStatus ? <span>Reload：{result.reloadStatus}</span> : null}
      </div>
      {result.reason ? <p className="muted">{result.reason}</p> : null}
      {result.items?.map((item) => (
        <div key={item.directory}>
          {item.directory} · <StatusBadge value={item.status} />
        </div>
      ))}
      {Object.entries(result.delivery ?? {}).map(([agent, status]) => (
        <div key={agent}>
          {agent} 文件投递 · <StatusBadge value={status} />
        </div>
      ))}
    </div>
  );
}

const resourceIcons: Record<PublicKind, IconName> = { skill: 'skill', mcp: 'mcp', plugin: 'package', instruction: 'instructions' };
type PublicAction = 'view' | 'copy' | 'apply' | 'withdraw';

export function ResourceWorkspace({ kind, actions, children }: { kind: PublicKind; actions: ReactNode; children: ReactNode }) {
  const [params, setParams] = useSearchParams();
  const shared = params.get('view') === 'shared';
  const templates = kind === 'skill' && !shared && params.get('tab') !== 'content';
  const [publishing, setPublishing] = useState(false);
  const client = useQueryClient();
  const session = useQuery({ queryKey: ['session'], queryFn: getSession });
  const canManage = session.data?.admin === true;
  function change(view: 'mine' | 'shared' | 'templates') {
    setParams((current) => {
      const next = new URLSearchParams(current);
      next.delete('version');
      next.delete('action');
      next.delete('tab');
      if (view === 'shared') next.set('view', 'shared'); else next.delete('view');
      if (view === 'templates') next.set('tab', 'templates');
      if (view === 'mine' && kind === 'skill') next.set('tab', 'content');
      return next;
    });
  }
  return <div className="page">
    <div className="page-head">
      <h1>{publicLabels[kind]}</h1>
      {shared ? canManage && <button type="button" className="btn btn-primary" onClick={() => setPublishing(true)}><Icon name="upload" size={15} />发布 / 更新资源</button> : actions}
    </div>
    <nav className="config-tabs" aria-label={`${publicLabels[kind]}资源视图`}>
      {kind === 'skill' ? <button className={`config-tab${templates ? ' active' : ''}`} aria-current={templates ? 'page' : undefined} onClick={() => change('templates')}>组合模板</button> : null}
      <button className={`config-tab${!shared && !templates ? ' active' : ''}`} aria-current={!shared && !templates ? 'page' : undefined} onClick={() => change('mine')}>我的{publicLabels[kind]}</button>
      <button className={`config-tab${shared ? ' active' : ''}`} aria-current={shared ? 'page' : undefined} onClick={() => change('shared')}>团队共享</button>
    </nav>
    {shared ? <SharedResources kind={kind} canManage={canManage} /> : <div className="resource-list">{children}</div>}
    {canManage && publishing ? <PublishDialog kind={kind} onClose={() => setPublishing(false)} onPublished={() => {
      setPublishing(false);
      void client.invalidateQueries({ queryKey: ['public-resources'] });
      void client.invalidateQueries({ queryKey: ['public-publish-choices', kind] });
      setParams((current) => { const next = new URLSearchParams(current); next.set('view', 'shared'); next.delete('version'); next.delete('action'); next.delete('tab'); return next; });
    }} /> : null}
  </div>;
}

function SharedResources({ kind, worker, agents, onSelect, canManage = false }: { kind: PublicKind; worker?: string; agents?: string[]; onSelect?: (version: PublicVersionSummary, action: PublicAction) => void; canManage?: boolean }) {
  const versions = useQuery({ queryKey: ['public-resources', kind], queryFn: () => listPublicVersions(kind) });
  const [params, setParams] = useSearchParams();
  const [keyword, setKeyword] = useState('');
  const id = worker ? null : params.get('version');
  const action = params.get('action');
  const mode = action === 'copy' || action === 'apply' || (action === 'withdraw' && canManage) ? action : 'view';
  const needle = keyword.trim().toLowerCase();
  const items = (versions.data?.items ?? []).filter((version) => !version.withdrawn && (!agents || !version.agent || agents.includes(version.agent)) && version.name.toLowerCase().includes(needle));
  function show(version: PublicVersionSummary, action: PublicAction) {
    if (onSelect) onSelect(version, action);
    else setParams((current) => { const next = new URLSearchParams(current); next.set('version', version.id); if (action === 'view') next.delete('action'); else next.set('action', action); return next; });
  }
  function entry(version: PublicVersionSummary) {
    return <SharedResourceEntry key={version.resourceId} version={version} maintain={canManage} onAction={show} />;
  }
  return <div className="resource-list">
    <div className="toolbar resource-toolbar">
      <label className="search-field"><Icon name="search" size={15} /><input aria-label={`搜索共享${publicLabels[kind]}`} placeholder="搜索名称" value={keyword} onChange={(event) => setKeyword(event.target.value)} /></label>
      <button type="button" className="btn btn-ghost btn-icon-only btn-refresh" aria-label="刷新共享资源" disabled={versions.isFetching} onClick={() => void versions.refetch()}><Icon name="refresh" size={14} /></button>
    </div>
    <ErrorBanner error={versions.error} />
    {versions.isPending ? <Loading /> : versions.isError && !versions.data ? null : !items.length ? <EmptyState icon={resourceIcons[kind]}><strong>{needle ? '没有匹配的资源' : `暂无共享${publicLabels[kind]}`}</strong></EmptyState> : kind === 'skill' ? <div className="skill-library-grid">{items.map(entry)}</div> : <div className="table-scroll"><table className="table">
      <thead><tr><th>名称</th>{kind === 'mcp' ? <><th>连接方式</th><th>状态</th></> : kind === 'plugin' ? <><th>Agent</th><th>来源</th><th>库快照版本</th></> : <th>Agent</th>}<th>发布</th><th aria-label="操作" /></tr></thead>
      <tbody>{items.map(entry)}</tbody>
    </table></div>}
    {id ? <PublicVersionDialog key={`${id}:${mode}`} id={id} mode={mode} onClose={() => setParams((current) => { const next = new URLSearchParams(current); next.delete('version'); next.delete('action'); return next; })} /> : null}
  </div>;
}

function SharedResourceEntry({ version, maintain, onAction }: { version: PublicVersionSummary; maintain: boolean; onAction: (version: PublicVersionSummary, action: PublicAction) => void }) {
  const [params] = useSearchParams();
  const published = new Date(version.publishedAt);
  const actions = <div className="row">
    <button type="button" className="btn btn-ghost btn-small" onClick={() => onAction(version, 'copy')}><Icon name="copy" size={14} />复制</button>
    <button type="button" className="btn btn-small" onClick={() => onAction(version, 'apply')}><Icon name="upload" size={14} />选用</button>
    {maintain ? <button type="button" className="btn btn-ghost btn-small config-danger" onClick={() => onAction(version, 'withdraw')}><Icon name="download" size={14} />下架</button> : null}
  </div>;
  if (version.kind === 'skill') return <article className="skill-library-card">
    <div className="skill-card-header"><Link className="skill-name-button" to={`/skills/${encodeURIComponent(version.id)}?view=shared${params.get('scope') === 'management' ? '&scope=management' : ''}`}><SkillIcon name={version.name} /><span className="resource-name">{version.name}</span></Link><div className="skill-actions skill-card-actions">{actions}</div></div>
    {version.sourceLabel ? <div className="skill-source"><span className="skill-source-icon" role="img" aria-label={version.sourceKind === 'github' ? 'GitHub' : '本地'}>{version.sourceKind === 'github' ? <GithubLogo size={17} /> : <FolderOpen size={17} />}</span>{version.sourceKind === 'github' ? <a className="skill-source-path" href={version.sourceLabel.startsWith('https://github.com/') ? version.sourceLabel : `https://github.com/${version.sourceLabel}`} target="_blank" rel="noreferrer">{version.sourceLabel.replace(/^https:\/\/github.com\//, '')}</a> : <span className="skill-source-path">{version.sourceLabel}</span>}</div> : null}
    <div className="resource-publication"><span>{version.author}</span><span>v{version.version}</span><time dateTime={version.publishedAt} title={published.toLocaleString()}>{published.toLocaleDateString()}</time></div>
  </article>;
  const name = <button type="button" className="config-name" onClick={() => onAction(version, 'view')}><span className="resource-name">{version.name}</span><span className="resource-meta">{version.author}</span></button>;
  return <tr>
    <td>{version.kind === 'plugin' ? <div className="resource-identity"><span className="resource-icon"><Icon name="package" size={18} /></span>{name}</div> : name}</td>
    {version.kind === 'mcp' ? <>
      <td>{version.transport ? <span className="badge">{version.transport === 'stdio' ? 'stdio' : 'Streamable HTTP'}</span> : null}</td>
      <td className={version.enabled ? undefined : 'muted'}>{version.enabled === undefined ? null : version.enabled ? '启用' : '停用'}</td>
    </> : <>
      <td>{version.agent ? <span className="badge">{version.agent === 'omp' ? 'OMP' : 'Codex'}</span> : null}</td>
      {version.kind === 'plugin' ? <><td className="resource-meta">{version.sourceLabel}</td><td>{version.pluginVersion ? <span className="badge">{version.pluginVersion}</span> : null}</td></> : null}
    </>}
    <td><div className="resource-release-cell"><span className="badge">v{version.version}</span><time className="resource-meta" dateTime={version.publishedAt} title={published.toLocaleString()}>{published.toLocaleDateString()}</time></div></td>
    <td className="table-actions">{actions}</td>
  </tr>;
}

type Choice = { key: string; name: string; sourceId: string; revision: number; plugin?: string };
function PublishDialog({
  kind,
  onClose,
  onPublished,
}: {
  kind: PublicKind;
  onClose: () => void;
  onPublished: (version: PublicVersion) => void;
}) {
  const [selected, setSelected] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const choices = useQuery({
    queryKey: ['public-publish-choices', kind],
    queryFn: async (): Promise<Choice[]> => {
      if (kind === 'plugin') {
        const sources = await Promise.all(
          (['codex', 'omp'] as const).map(async (agent) =>
            readJson<{ items: Schemas['PluginSource'][] }>(await authedFetch(`/v1/plugin-sources?agent=${agent}`)),
          ),
        );
        return sources.flatMap((list) =>
          list.items.flatMap((source) =>
            source.plugins.map((plugin) => ({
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
        return (await readJson<{ items: Schemas['MCPSource'][] }>(await authedFetch('/v1/mcp-sources'))).items
          .filter((item) => !!item.id)
          .map((item) => ({ key: item.id!, sourceId: item.id!, name: item.name, revision: item.revision ?? 0 }));
      if (kind === 'skill')
        return (await readJson<Schemas['SkillList']>(await authedFetch('/v1/skills'))).items.map((item) => ({
          key: item.id,
          sourceId: item.id,
          name: item.name,
          revision: item.revision,
        }));
      return (await readJson<{ items: Schemas['Instruction'][] }>(await authedFetch('/v1/instructions'))).items.map(
        (item) => ({ key: item.id, sourceId: item.id, name: item.name, revision: item.revision }),
      );
    },
  });
  const source = choices.data?.find((choice) => choice.key === selected);
  return (
    <Dialog title={`发布${publicLabels[kind]}`} onDismiss={onClose} dismissDisabled={busy}>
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
          <button className="btn" disabled={busy} onClick={onClose}>
            取消
          </button>
          <button
            className="btn btn-primary"
            disabled={busy || !source}
            onClick={async () => {
              if (!source) return;
              setBusy(true);
              setError(null);
              try {
                onPublished(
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
                  ),
                );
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
  mode = 'view',
  worker,
  agents,
  onClose,
  onApplied,
}: {
  id: string;
  mode?: PublicAction;
  worker?: string;
  agents?: string[];
  onClose: () => void;
  onApplied?: () => void;
}) {
  const version = useQuery({ queryKey: ['public-version', id], queryFn: () => getPublicVersion(id) });
  const [params] = useSearchParams();
  const client = useQueryClient();
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const v = version.data;
  const titles = { view: '', copy: '复制 · ', apply: '选用 · ', withdraw: '下架 · ' };
  const unavailable = v && mode !== 'view' && (v.withdrawn || !v.current);
  if (mode === 'view' && v) {
    if (v.skill) return <Navigate to={`/skills/${encodeURIComponent(v.id)}?view=shared${params.get('scope') === 'management' ? '&scope=management' : ''}`} replace />;
    if (v.instruction) return <InstructionDialog value={v.instruction} onClose={onClose} />;
    if (v.mcp) return <MCPSourceDialog source={v.mcp} onClose={onClose} />;
    if (v.plugin?.plugins[0]) return <PluginDetailDialog source={v.plugin} plugin={v.plugin.plugins[0]} onClose={onClose} />;
  }
  return <Dialog title={`${titles[mode]}${v?.name ?? '资源'}`} onDismiss={onClose} dismissDisabled={busy}>
    <ErrorBanner error={unavailable ? '资源已更新或下架' : error ?? version.error ?? (v && mode === 'view' ? '资源详情不完整' : null)} />
    {v && !unavailable && mode !== 'view' ? mode === 'copy' ? <CopyPublic version={v} onBusy={setBusy} /> : mode === 'apply' ? <ApplyPublic version={v} worker={worker} agents={agents} onBusy={setBusy} onApplied={onApplied} /> : <div className="dialog-actions">
      <button className="btn" disabled={busy} onClick={onClose}>取消</button>
      <button className="btn btn-danger" disabled={busy} onClick={async () => {
        setBusy(true);
        setError(null);
        try {
          await expectNoContent(await authedFetch(`/v1/public-resources/${id}/withdraw`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' }));
          void client.invalidateQueries({ queryKey: ['public-resources'] });
          onClose();
        } catch (err) { setError(err); } finally { setBusy(false); }
      }}><Icon name="download" size={14} />确认下架</button>
    </div> : version.isPending ? <Loading /> : null}
  </Dialog>;
}
function CopyPublic({ version, onBusy }: { version: PublicVersion; onBusy: (busy: boolean) => void }) {
  const [name, setName] = useState(version.name);
  const [binding, setBinding] = useState<Binding>({});
  const [result, setResult] = useState<{ id: string } | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const client = useQueryClient();
  return (
    <fieldset className="form-fields stack" disabled={busy || !!result}>
      <legend>独立私人副本</legend>
      {version.plugin ? <Field label="原生名称">{name}</Field> : (
        <label className="form-field">
          <span>名称</span>
          <input value={name} onChange={(event) => setName(event.target.value)} />
        </label>
      )}
      {version.mcp ? <PublicBindings source={version.mcp} value={binding} onChange={setBinding} /> : null}
      <ErrorBanner error={error} />
      {result ? (
        <p role="status">
          <Link to={privateResourcePaths[version.kind]}>{name} · 已复制</Link>
        </p>
      ) : (
        <button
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
      )}
    </fieldset>
  );
}
function ApplyPublic({
  version,
  worker,
  agents,
  onBusy,
  onApplied,
}: {
  version: PublicVersion;
  worker?: string;
  agents?: string[];
  onBusy: (busy: boolean) => void;
  onApplied?: () => void;
}) {
  const [params] = useSearchParams();
  const environments = useQuery({
    queryKey: ['containers', 'public-resource-targets'],
    queryFn: listAllContainers,
    enabled: !worker,
  });
  const [selected, setSelected] = useState(worker ?? '');
  const [preferredAgent, setPreferredAgent] = useState<'codex' | 'omp'>('codex');
  const [reload, setReload] = useState(false);
  const [binding, setBinding] = useState<Binding>({});
  const [preview, setPreview] = useState<Schemas['PublicApplyPreview'] | null>(null);
  const [result, setResult] = useState<Schemas['PublicApplyResult'] | null>(null);
  const [native, setNative] = useState<Schemas['NativePluginInventory'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const writing = useRef(false);
  const client = useQueryClient();
  const fixedAgent = version.plugin?.agent ?? version.instruction?.agent;
  const targets = (environments.data ?? []).filter(
    (item) => item.status === 'running' && (!fixedAgent || item.agents?.includes(fixedAgent)),
  );
  const target = targets.find((item) => item.id === selected);
  const availableAgents = (['codex', 'omp'] as const).filter((value) => (worker ? agents : target?.agents)?.includes(value));
  const agent = fixedAgent ?? (availableAgents.includes(preferredAgent) ? preferredAgent : availableAgents[0]);
  const canPreview = !!(worker || target) && (version.kind !== 'mcp' || !!agent) && bindingComplete(version, binding);
  const request: Schemas['PublicApplyRequest'] = { agent, reload, binding };
  async function act(apply: boolean) {
    if (writing.current || !canPreview || (apply && !preview?.confirmation)) return;
    writing.current = true;
    setBusy(true);
    onBusy(true);
    setError(null);
    try {
      if (!apply) setPreview(await previewPublicVersion(selected, version.id, request));
      else {
        setResult(await applyPublicVersion(selected, version.id, { ...request, confirmation: preview?.confirmation }));
        setBinding({});
        onApplied?.();
        if (version.plugin) {
          try {
            setNative(await listNativePlugins(selected, version.plugin.agent));
          } catch (readbackError) {
            setError(readbackError);
          }
        }
      }
    } catch (err) {
      setError(err);
      if (apply && !(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408))
        setResult({ status: 'unknown' });
      setPreview(null);
    } finally {
      if (apply) void client.invalidateQueries({ predicate: (query) => ['accepted-public-resources', 'worker-instructions', 'worker-skill-inventory', 'worker-mcp', 'worker-mcp-native', 'native-plugins', 'injection'].includes(String(query.queryKey[0])) });
      writing.current = false;
      setBusy(false);
      onBusy(false);
    }
  }
  return (
    <fieldset className="form-fields stack" disabled={busy}>
      {!worker ? (
        <div className="form-field">
          <span>目标环境</span>
          <SelectMenu
            ariaLabel="公共资源目标环境"
            value={selected}
            onChange={(value) => { setSelected(value); setPreview(null); }}
            disabled={!!result || environments.isPending || !targets.length}
            placeholder={environments.isPending ? '加载环境…' : targets.length ? '选择环境' : '没有可用环境'}
            searchable
            options={targets.map((item) => ({ value: item.id, label: item.name }))}
          />
        </div>
      ) : (
        <Field label="目标环境">{worker}</Field>
      )}
      {!result && version.mcp ? (
        <>
          {availableAgents.length > 1 ? <div className="form-field">
            <span>目标 Agent</span>
            <SelectMenu
              ariaLabel="MCP 目标 Agent"
              value={agent ?? ''}
              onChange={(value) => {
                if (value === 'codex' || value === 'omp') {
                  setPreferredAgent(value);
                  setPreview(null);
                }
              }}
              options={availableAgents.map((value) => ({ value, label: value === 'codex' ? 'Codex' : 'OMP' }))}
            />
          </div> : agent ? <Field label="目标 Agent">{agent === 'codex' ? 'Codex' : 'OMP'}</Field> : null}
          {agent ? <PublicBindings source={version.mcp} value={binding} onChange={(value) => { setBinding(value); setPreview(null); }} /> : null}
        </>
      ) : null}
      {!result && version.kind !== 'plugin' ? (
        <label className="resource-reload">
          <input type="checkbox" checked={reload} onChange={(event) => { setReload(event.target.checked); setPreview(null); }} />
          <span>Reload 兼容会话</span>
        </label>
      ) : null}
      <ErrorBanner error={error ?? environments.error} />
      {result ? (
        <>
          <PublicResult result={result} />
          {version.plugin ? (
            <div className="resource-result-detail">
              <Field label="实际安装版本">{native?.plugins.find((item) => item.id === version.plugin?.plugins[0]?.id)?.version ?? '未确认'}</Field>
              <button type="button" className="btn btn-ghost btn-icon-only" aria-label="刷新原生安装状态" onClick={async () => {
                try {
                  setNative(await listNativePlugins(selected, version.plugin!.agent));
                  setError(null);
                } catch (err) {
                  setError(err);
                }
              }}><Icon name="refresh" size={15} /></button>
            </div>
          ) : null}
          {!worker ? <div className="dialog-actions"><Link className="btn" to={`/environments/${selected}?tab=resources&resource=${version.kind}${params.get('scope') === 'management' ? '&scope=management' : ''}`}>查看环境</Link></div> : null}
        </>
      ) : preview ? (
        <>
          <div className="resource-preview">
            <Field label="共享版本">v{version.version}</Field>
            {preview.path ? <Field label="目标文件"><code>{preview.path}</code></Field> : null}
            {preview.replace?.length ? <Field label="覆盖目录">{preview.replace.join('、')}</Field> : null}
            {version.plugin ? <>
              <Field label="原生来源"><code>{version.plugin.url}</code></Field>
              <Field label="采用"><span className="badge">新会话</span> <span className="resource-meta">第三方可变来源</span></Field>
            </> : null}
          </div>
          <div className="dialog-actions">
            <button type="button" className="btn" onClick={() => setPreview(null)}>返回</button>
            <button type="button" className="btn btn-primary" disabled={!canPreview} onClick={() => void act(true)}><Icon name="upload" size={14} />确认选用</button>
          </div>
        </>
      ) : (
        <div className="dialog-actions"><button type="button" className="btn btn-primary" disabled={!canPreview} onClick={() => void act(false)}>预览</button></div>
      )}
    </fieldset>
  );
}


export function ResourcePicker({ kind, worker, agents, disabled, onApplied, children }: {
  kind: PublicKind; worker: string; agents?: string[]; disabled?: boolean; onApplied?: () => void;
  children: (close: () => void) => ReactNode;
}) {
  const [selection, setSelection] = useState<'closed' | 'browse' | { id: string; mode: PublicAction }>('closed');
  const [view, setView] = useState<'mine' | 'shared'>('mine');
  return <>
    <button type="button" className="btn btn-small" disabled={disabled} onClick={() => setSelection('browse')}><Icon name="plus" size={14} />选择{publicLabels[kind]}</button>
    {selection === 'browse' ? <Dialog title={`选择${publicLabels[kind]}`} onDismiss={() => setSelection('closed')} wide>
      <div className="stack"><nav className="config-tabs" aria-label="资源来源">
        <button className={`config-tab${view === 'mine' ? ' active' : ''}`} onClick={() => setView('mine')}>我的资源</button>
        <button className={`config-tab${view === 'shared' ? ' active' : ''}`} onClick={() => setView('shared')}>团队共享</button>
      </nav>
      {view === 'mine' ? children(() => setSelection('closed')) : <SharedResources kind={kind} worker={worker} agents={agents} onSelect={(version, mode) => setSelection({ id: version.id, mode })} />}
      {view === 'mine' && kind === 'mcp' ? <div className="dialog-actions"><button type="button" className="btn" onClick={() => setSelection('closed')}>完成选择</button></div> : null}
      </div>
    </Dialog> : null}
    {typeof selection === 'object' ? <PublicVersionDialog key={`${selection.id}:${selection.mode}`} id={selection.id} mode={selection.mode} worker={worker} agents={agents} onApplied={onApplied} onClose={() => setSelection('browse')} /> : null}
  </>;
}

export function AcceptedResourceTags({ kind, worker, agents }: { kind: PublicKind; worker: string; agents?: string[] }) {
  const accepted = useQuery({ queryKey: ['accepted-public-resources', worker], queryFn: () => acceptedPublicResources(worker) });
  const [viewing, setViewing] = useState<string | null>(null);
  const uses = accepted.data?.items.filter((use) => use.kind === kind) ?? [];
  return <>
    <ErrorBanner error={accepted.error} />
    {uses.length ? <div className="row">{uses.map((use) => {
      return <button className="badge" key={`${use.versionId}:${use.target}`} onClick={() => setViewing(use.versionId)}>{use.name} · v{use.version} · {use.target}{use.result?.status ? <StatusBadge value={use.result.status} /> : null}</button>;
    })}</div> : null}
    {viewing ? <PublicVersionDialog key={viewing} id={viewing} worker={worker} agents={agents} onClose={() => setViewing(null)} /> : null}
  </>;
}
