import { useRef, useState, type ReactNode } from 'react';
import { Link, useSearchParams } from 'react-router-dom';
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
import { SkillFiles } from './SkillDetail';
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
export function PublicContent({ version }: { version: PublicVersion }) {
  return (
    <div className="stack">
      <div className="field-grid">
        <Field label="作者">{version.author}</Field>
        <Field label="公共版本">v{version.version}</Field>
        <Field label="发布时间">{version.publishedAt}</Field>
        <Field label="原私人修订">{version.sourceRevision}（独立编号）</Field>
      </div>
      {version.skill ? (
        <>
          <Field label="覆盖目录">{version.skill.directory}（整个同名目录）</Field>
          <SkillFiles files={version.files ?? []} />
        </>
      ) : null}
      {version.instruction ? (
        <>
          <Field label="Agent">{version.instruction.agent}</Field>
          <Field label="覆盖范围">用户级 AGENTS.md；保留其他 Agent 与项目文件</Field>
          <pre className="skill-file-text">
            <code>{version.instruction.content}</code>
          </pre>
        </>
      ) : null}
      {version.mcp ? (
        <>
          <Field label="连接">{version.mcp.transport === 'stdio' ? version.mcp.command : version.mcp.url}</Field>
          <Field label="参数">{JSON.stringify(version.mcp.args ?? [])}</Field>
          <Field label="个人必填键">
            {[...Object.keys(version.mcp.env ?? {}), ...Object.keys(version.mcp.headers ?? {})].join('、') || '无'}
          </Field>
          <p className="muted">
            作者的 env/header 值、Secret
            引用和摘要不会公开。直接选用与复制均须填写自己的完整绑定；只覆盖平台管理的连接。
          </p>
        </>
      ) : null}
      {version.plugin ? (
        <>
          <Field label="市场传输">
            {version.plugin.kind ?? 'git'} · {version.plugin.url}
          </Field>
          <Field label="插件本体来源">
            <pre className="skill-file-text">{JSON.stringify(version.plugin.plugins[0]?.source ?? {}, null, 2)}</pre>
          </Field>
          <p className="muted">
            第三方代码，以 Worker
            用户权限执行，非沙箱。公共定义不固定外部可变制品；实际安装版本另行读取。新会话生效，不自动信任 Hook。Codex
            更新会涉及该市场的全部已配置插件。
          </p>
        </>
      ) : null}
    </div>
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
      <p className="muted">受理不等于原生生效；未知结果不自动重放。实际连接、会话采用和原生版本以环境装配读回为准。</p>
    </div>
  );
}

const resourceIcons: Record<PublicKind, IconName> = { skill: 'skill', mcp: 'mcp', plugin: 'package', instruction: 'instructions' };

export function ResourceWorkspace({ kind, actions, children }: { kind: PublicKind; actions: ReactNode; children: ReactNode }) {
  const [params, setParams] = useSearchParams();
  const shared = params.get('view') === 'shared';
  const templates = kind === 'skill' && !shared && params.get('tab') === 'templates';
  const [publishing, setPublishing] = useState(false);
  const client = useQueryClient();
  function change(view: 'mine' | 'shared' | 'templates') {
    setParams((current) => {
      const next = new URLSearchParams(current);
      next.delete('version');
      next.delete('tab');
      if (view === 'shared') next.set('view', 'shared'); else next.delete('view');
      if (view === 'templates') next.set('tab', 'templates');
      return next;
    });
  }
  return <div className="page">
    <div className="page-head"><h1>{publicLabels[kind]}</h1><div className="row"><button className="btn" onClick={() => setPublishing(true)}><Icon name="upload" size={15} />分享资源</button>{!shared ? actions : null}</div></div>
    <nav className="config-tabs" aria-label={`${publicLabels[kind]}资源视图`}>
      <button className={`config-tab${!shared && !templates ? ' active' : ''}`} aria-current={!shared && !templates ? 'page' : undefined} onClick={() => change('mine')}>我的{publicLabels[kind]}</button>
      <button className={`config-tab${shared ? ' active' : ''}`} aria-current={shared ? 'page' : undefined} onClick={() => change('shared')}>团队共享</button>
      {kind === 'skill' ? <button className={`config-tab${templates ? ' active' : ''}`} aria-current={templates ? 'page' : undefined} onClick={() => change('templates')}>组合模板</button> : null}
    </nav>
    {shared ? <SharedResources kind={kind} /> : children}
    {publishing ? <PublishDialog kind={kind} onClose={() => setPublishing(false)} onPublished={(version) => {
      setPublishing(false);
      void client.invalidateQueries({ queryKey: ['public-resources'] });
      void client.invalidateQueries({ queryKey: ['public-publish-choices', kind] });
      setParams((current) => { const next = new URLSearchParams(current); next.set('view', 'shared'); next.set('version', version.id); next.delete('tab'); return next; });
    }} /> : null}
  </div>;
}

function SharedResources({ kind, worker, onSelect }: { kind: PublicKind; worker?: string; onSelect?: (version: PublicVersionSummary) => void }) {
  const versions = useQuery({ queryKey: ['public-resources', kind], queryFn: () => listPublicVersions(kind) });
  const [params, setParams] = useSearchParams();
  const [keyword, setKeyword] = useState('');
  const id = worker ? null : params.get('version');
  const needle = keyword.trim().toLowerCase();
  const grouped = new Map<string, PublicVersionSummary[]>();
  for (const version of versions.data?.items ?? []) {
    if (worker && version.withdrawn) continue;
    const group = grouped.get(version.resourceId);
    if (group) group.push(version); else grouped.set(version.resourceId, [version]);
  }
  const groups = [...grouped.values()]
    .filter((group) => group.some((version) => `${version.name} ${version.author}`.toLowerCase().includes(needle)))
    .map((group) => group.sort((a, b) => b.version - a.version));
  function show(version: PublicVersionSummary) {
    if (onSelect) onSelect(version);
    else setParams((current) => { const next = new URLSearchParams(current); next.set('version', version.id); return next; });
  }
  return <div className="stack">
    <div className="toolbar"><label className="search-field"><Icon name="search" size={15} /><input aria-label={`搜索共享${publicLabels[kind]}`} placeholder="搜索名称或作者" value={keyword} onChange={(event) => setKeyword(event.target.value)} /></label><button className="btn btn-ghost btn-icon-only btn-refresh" aria-label="刷新共享资源" disabled={versions.isFetching} onClick={() => void versions.refetch()}><Icon name="refresh" size={14} /></button></div>
    <ErrorBanner error={versions.error} />
    {versions.isPending ? <Loading /> : versions.isError && !versions.data ? null : !groups.length ? <EmptyState icon={resourceIcons[kind]}><strong>{needle ? '没有匹配的资源' : `暂无共享${publicLabels[kind]}`}</strong><p>{needle ? '试试其他名称或作者。' : '可从自己的资源发布一份固定版本，供团队按需选用。'}</p></EmptyState> : kind === 'skill' ? <div className="skill-library-grid">{groups.map((group) => <SharedResourceEntry key={group[0].resourceId} versions={group} selectedId={id} onVersion={show} />)}</div> : <div className="table-scroll"><table className="table">
      <thead><tr><th>名称</th>{kind === 'mcp' ? <><th>连接方式</th><th>状态</th></> : kind === 'plugin' ? <><th>Agent</th><th>来源</th><th>库快照版本</th></> : <><th>Agent</th><th>原生文件名</th></>}<th>公共版本</th>{kind === 'plugin' ? <th>发布时间</th> : null}<th aria-label="操作" /></tr></thead>
      <tbody>{groups.map((group) => <SharedResourceEntry key={group[0].resourceId} versions={group} selectedId={id} onVersion={show} />)}</tbody>
    </table></div>}
    {groups.length ? <p className="list-summary">共 {groups.length} 份资源 · 每份资源内可选择已发布版本，已有环境不会自动升级</p> : null}
    {id ? <PublicVersionDialog key={id} id={id} onClose={() => setParams((current) => { const next = new URLSearchParams(current); next.delete('version'); return next; })} onVersion={show} /> : null}
  </div>;
}

function PublicVersionChoice({ versions, selected, onVersion }: { versions: PublicVersionSummary[]; selected: PublicVersionSummary; onVersion: (version: PublicVersionSummary) => void }) {
  return <div className="row">
    {versions.length === 1 ? <span className="badge">v{selected.version}</span> : <SelectMenu ariaLabel={`${selected.name} 发布版本`} value={selected.id} onChange={(id) => { const version = versions.find((item) => item.id === id); if (version) onVersion(version); }} options={versions.map((version) => ({ value: version.id, label: `v${version.version}${version.withdrawn ? ' · 已下架' : ''}`, note: new Date(version.publishedAt).toLocaleDateString() }))} />}
    {selected.withdrawn ? <span className="badge badge-warn">已下架</span> : null}
  </div>;
}

function SharedResourceEntry({ versions, selectedId, onVersion }: { versions: PublicVersionSummary[]; selectedId: string | null; onVersion: (version: PublicVersionSummary) => void }) {
  const version = versions.find((item) => item.id === selectedId) ?? versions.find((item) => !item.withdrawn) ?? versions[0];
  const choice = <PublicVersionChoice versions={versions} selected={version} onVersion={onVersion} />;
  if (version.kind === 'skill') return <article className="skill-library-card">
    <div className="skill-card-header"><button className="skill-name-button" onClick={() => onVersion(version)}><SkillIcon name={version.name} /><span className="resource-name">{version.name}</span></button></div>
    <div className="skill-source"><span className="skill-source-icon" role="img" aria-label={version.sourceKind === 'github' ? 'GitHub' : '本地'}>{version.sourceKind === 'github' ? <GithubLogo size={17} /> : <FolderOpen size={17} />}</span>{version.sourceKind === 'github' && version.sourceLabel ? <a className="skill-source-path" href={version.sourceLabel.startsWith('https://github.com/') ? version.sourceLabel : `https://github.com/${version.sourceLabel}`} target="_blank" rel="noreferrer">{version.sourceLabel.replace(/^https:\/\/github.com\//, '')}</a> : <span className="skill-source-path">{version.sourceLabel || '本地目录'}</span>}</div>
    <div className="row">{choice}<span className="resource-meta">{version.author} · 团队共享</span></div>
  </article>;
  return <tr>
    <td><button className="config-name" onClick={() => onVersion(version)}><span className="resource-name">{version.name}</span><span className="resource-meta">{version.author} · 团队共享</span></button></td>
    {version.kind === 'mcp' ? <><td><span className="badge">{version.transport === 'stdio' ? 'stdio' : version.transport === 'http' ? 'Streamable HTTP' : '未声明'}</span></td><td className={version.enabled ? undefined : 'muted'}>{version.enabled === undefined ? '未声明' : version.enabled ? '启用' : '停用'}</td></> : version.kind === 'plugin' ? <><td><span className="badge">{version.agent === 'codex' ? 'Codex' : version.agent === 'omp' ? 'OMP' : '未声明'}</span></td><td><span className="resource-meta">{version.sourceLabel || '—'}</span></td><td>{version.pluginVersion ? <span className="badge">{version.pluginVersion}</span> : <span className="muted">—</span>}</td></> : <><td><span className="badge instruction-agent">{version.agent === 'omp' ? 'OMP' : version.agent === 'codex' ? 'Codex' : '未声明'}</span></td><td className="mono">AGENTS.md</td></>}
    <td>{choice}</td>{version.kind === 'plugin' ? <td className="resource-meta">{new Date(version.publishedAt).toLocaleString()}</td> : null}
    <td className="table-actions"><button className="btn btn-ghost btn-small" onClick={() => onVersion(version)}>查看</button></td>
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
        <p>发布当前完整定义的不可变副本。私人编辑不会改写已发布版本；之后可再次发布新版。</p>
        {kind === 'mcp' ? (
          <p>全部 env/header 值将删除，仅公开必填键；也请核对命令、参数与 URL 中没有手填的秘密。</p>
        ) : null}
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

function PublicUpdate({
  currentVersion,
  candidate,
  onVersion,
}: {
  currentVersion: number;
  candidate: PublicVersionSummary;
  onVersion: (version: PublicVersionSummary) => void;
}) {
  const [open, setOpen] = useState(false);
  const detail = useQuery({
    queryKey: ['public-version', candidate.id],
    queryFn: () => getPublicVersion(candidate.id),
    enabled: open,
  });
  return (
    <details onToggle={(event) => setOpen(event.currentTarget.open)}>
      <summary>比较当前 v{currentVersion} → {candidate.name} · v{candidate.version}</summary>
      {open ? (
        <>
          <p className="muted">当前固定版本内容保留在上方；以下是候选版本的完整定义。查看不会修改任何环境。</p>
          <ErrorBanner error={detail.error} />
          {detail.isPending ? <Loading /> : detail.data ? <PublicContent version={detail.data} /> : null}
          <button className="btn btn-small" onClick={() => onVersion(candidate)}>转到此确切版本并重新确认</button>
        </>
      ) : null}
    </details>
  );
}

function PublicVersionDialog({
  id,
  worker,
  agents,
  acceptedResult,
  onClose,
  onVersion,
}: {
  id: string;
  worker?: string;
  agents?: string[];
  acceptedResult?: Schemas['PublicApplyResult'];
  onClose: () => void;
  onVersion: (version: PublicVersionSummary) => void;
}) {
  const [params] = useSearchParams();
  const version = useQuery({ queryKey: ['public-version', id], queryFn: () => getPublicVersion(id) });
  const session = useQuery({ queryKey: ['session'], queryFn: getSession });
  const client = useQueryClient();
  const [mode, setMode] = useState<'copy' | 'apply' | 'withdraw' | null>(null);
  const [updates, setUpdates] = useState<PublicVersionSummary[] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const v = version.data;
  const targetAgent = v?.plugin?.agent ?? v?.instruction?.agent;
  const compatible = !agents || !targetAgent || agents.includes(targetAgent);
  return (
    <Dialog
      title={v ? `${v.name} · 公共 v${v.version}${v.withdrawn ? ' · 已下架' : ''}` : '公共版本'}
      onDismiss={onClose}
      dismissDisabled={busy}
      wide
    >
      <div className="stack">
        <ErrorBanner error={error ?? version.error} />
        {v ? (
          <>
            {acceptedResult ? <PublicResult result={acceptedResult} /> : null}
            <PublicContent version={v} />
            <div className="dialog-actions">
              <button className="btn" disabled={busy} onClick={onClose}>
                关闭
              </button>
              <button
                className="btn"
                disabled={busy}
                onClick={async () => {
                  setBusy(true);
                  setError(null);
                  try {
                    const value = await readJson<Schemas['PublicVersionList']>(
                      await authedFetch(`/v1/public-resources/${id}/updates`),
                    );
                    setUpdates(value.items);
                  } catch (err) {
                    setError(err);
                  } finally {
                    setBusy(false);
                  }
                }}
              >
                检查新版本
              </button>
              {!v.withdrawn ? (
                <>
                  <button className="btn" disabled={busy} onClick={() => setMode('copy')}>
                    复制到我的资源
                  </button>
                  <button className="btn btn-primary" disabled={busy || !compatible} title={!compatible ? '此环境未安装目标 Agent' : undefined} onClick={() => setMode('apply')}>
                    直接选用此版本
                  </button>
                </>
              ) : null}
              {session.data?.id === v.authorId ||
              (session.data?.admin &&
                params.get('scope') === 'management') ? (
                <button className="btn btn-danger" disabled={busy} onClick={() => setMode('withdraw')}>
                  下架
                </button>
              ) : null}
            </div>
            {updates ? (
              <div>
                {updates.length ? (
                  updates.map((next) => (
                    <PublicUpdate key={next.id} currentVersion={v.version} candidate={next} onVersion={onVersion} />
                  ))
                ) : (
                  <p className="muted">没有更新的可用版本；未修改任何环境。</p>
                )}
              </div>
            ) : null}
            {mode === 'copy' ? (
              <CopyPublic version={v} onBusy={setBusy} />
            ) : mode === 'apply' ? (
              <ApplyPublic version={v} worker={worker} agents={agents} onBusy={setBusy} />
            ) : mode === 'withdraw' ? (
              <div className="stack">
                <p>下架拒绝新的直接选择、复制和更新；已接受操作、已装配内容和独立私有副本不受影响。</p>
                <div className="dialog-actions">
                  {[false, true].map((all) => (
                    <button
                      className="btn btn-danger"
                      key={String(all)}
                      disabled={busy}
                      onClick={async () => {
                        setBusy(true);
                        setError(null);
                        try {
                          await expectNoContent(
                            await authedFetch(`/v1/public-resources/${id}/withdraw`, {
                              method: 'POST',
                              headers: { 'Content-Type': 'application/json' },
                              body: JSON.stringify({ all }),
                            }),
                          );
                          setMode(null);
                          await version.refetch();
                          void client.invalidateQueries({ queryKey: ['public-resources'] });
                        } catch (err) {
                          setError(err);
                        } finally {
                          setBusy(false);
                        }
                      }}
                    >
                      {all ? '确认下架整个资源' : '确认只下架此版本'}
                    </button>
                  ))}
                </div>
              </div>
            ) : null}
          </>
        ) : (
          <Loading />
        )}
      </div>
    </Dialog>
  );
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
      {version.plugin ? <Field label="原生名称">{name}（副本保留原生名称；其来源定义可独立编辑）</Field> : (
        <label className="form-field">
          <span>名称</span>
          <input value={name} onChange={(event) => setName(event.target.value)} />
        </label>
      )}
      {version.mcp ? <PublicBindings source={version.mcp} value={binding} onChange={setBinding} /> : null}
      <ErrorBanner error={error} />
      {result ? (
        <p role="status">
          副本已创建：<Link to={privateResourcePaths[version.kind]}>{result.id} · 管理我的资源</Link>
          。公共下架不影响此副本。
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
          确认复制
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
}: {
  version: PublicVersion;
  worker?: string;
  agents?: string[];
  onBusy: (busy: boolean) => void;
}) {
  const [params] = useSearchParams();
  const environments = useQuery({
    queryKey: ['containers', 'public-resource-targets'],
    queryFn: listAllContainers,
    enabled: !worker,
  });
  const [selected, setSelected] = useState(worker ?? '');
  const [agent, setAgent] = useState<'codex' | 'omp'>(version.plugin?.agent ?? version.instruction?.agent ?? (agents?.includes('codex') === false ? 'omp' : 'codex'));
  const [reload, setReload] = useState(false);
  const [binding, setBinding] = useState<Binding>({});
  const [preview, setPreview] = useState<Schemas['PublicApplyPreview'] | null>(null);
  const [result, setResult] = useState<Schemas['PublicApplyResult'] | null>(null);
  const [native, setNative] = useState<Schemas['NativePluginInventory'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const writing = useRef(false);
  const client = useQueryClient();
  const targets = (environments.data ?? []).filter(
    (item) =>
      item.status === 'running' &&
      ((!version.plugin && !version.instruction) ||
        item.agents?.includes(version.plugin?.agent ?? version.instruction?.agent ?? agent)),
  );
  const request: Schemas['PublicApplyRequest'] = { agent, reload, binding };
  async function act(apply: boolean) {
    if (writing.current) return;
    writing.current = true;
    setBusy(true);
    onBusy(true);
    setError(null);
    try {
      if (!apply) setPreview(await previewPublicVersion(selected, version.id, request));
      else {
        setResult(await applyPublicVersion(selected, version.id, { ...request, confirmation: preview?.confirmation }));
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
        setResult({ status: 'unknown', reason: '请求结果未确认；先读回，不自动重试。' });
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
      <legend>直接选用公共 v{version.version}（不创建私人副本）</legend>
      {!worker ? (
        <SelectMenu
          ariaLabel="公共资源目标环境"
          value={selected}
          onChange={(value) => {
            setSelected(value);
            setPreview(null);
            setResult(null);
            setNative(null);
          }}
          disabled={!!result}
          searchable
          options={targets.map((item) => ({ value: item.id, label: item.name }))}
        />
      ) : (
        <Field label="目标环境">{worker}</Field>
      )}
      {version.mcp ? (
        <>
          <SelectMenu
            ariaLabel="MCP 目标 Agent"
            value={agent}
            onChange={(value) => {
              if (value === 'codex' || value === 'omp') {
                setAgent(value);
                setPreview(null);
              }
            }}
            disabled={!!result}
            options={(['codex', 'omp'] as const).filter((value) => !agents || agents.includes(value)).map((value) => ({ value, label: value === 'codex' ? 'Codex' : 'OMP' }))}
          />
          <PublicBindings
            source={version.mcp}
            value={binding}
            onChange={(value) => {
              setBinding(value);
              setPreview(null);
            }}
          />
        </>
      ) : null}
      {version.kind !== 'plugin' ? (
        <label>
          <input
            type="checkbox"
            checked={reload}
            disabled={!!result}
            onChange={(event) => {
              setReload(event.target.checked);
              setPreview(null);
            }}
          />
          显式 Reload 合格的已有会话；否则新会话生效
        </label>
      ) : null}
      <ErrorBanner error={error ?? environments.error} />
      {result ? (
        <>
          <PublicResult result={result} />
          {version.plugin ? (
            <>
              <button
                className="btn"
                onClick={async () => {
                  try {
                    setNative(await listNativePlugins(selected, version.plugin!.agent));
                    setError(null);
                  } catch (err) {
                    setError(err);
                  }
                }}
              >
                刷新原生安装状态
              </button>
              {native ? (
                <Field label="实际安装版本">
                  {native.plugins.find((item) => item.id === version.plugin?.plugins[0]?.id)?.version ?? '未确认'} ·{' '}
                  {native.plugins.find((item) => item.id === version.plugin?.plugins[0]?.id)?.source ?? '来源未确认'}
                </Field>
              ) : null}
            </>
          ) : null}
          {!worker ? <Link to={`/environments/${selected}?tab=resources&resource=${version.kind}${params.get('scope') === 'management' ? '&scope=management' : ''}`}>查看环境中的{publicLabels[version.kind]}与原生结果</Link> : <p className="muted">关闭后可在当前资源面板查看接受内容与原生结果。</p>}
        </>
      ) : preview ? (
        <>
          <Field label="覆盖范围">
            {preview.replace?.join('、') ??
              preview.path ??
              (version.kind === 'mcp' ? '替换所选 Agent 的平台连接集合，保留其他已接受来源' : '指定原生 Plugin')}
          </Field>
          {preview.warning ? <p className="muted">{preview.warning}</p> : null}
          <button className="btn btn-primary" onClick={() => void act(true)}>
            确认选用公共 v{version.version}
          </button>
        </>
      ) : (
        <button
          className="btn btn-primary"
          disabled={!selected || !bindingComplete(version, binding)}
          onClick={() => void act(false)}
        >
          预览此确切版本
        </button>
      )}
    </fieldset>
  );
}


export function ResourcePicker({ kind, worker, agents, disabled, onApplied, children }: {
  kind: PublicKind; worker: string; agents?: string[]; disabled?: boolean; onApplied?: () => void;
  children: (close: () => void) => ReactNode;
}) {
  const [selection, setSelection] = useState<'closed' | 'browse' | { id: string }>('closed');
  const [view, setView] = useState<'mine' | 'shared'>('mine');
  return <>
    <button type="button" className="btn btn-small" disabled={disabled} onClick={() => setSelection('browse')}><Icon name="plus" size={14} />选择{publicLabels[kind]}</button>
    {selection === 'browse' ? <Dialog title={`选择${publicLabels[kind]}`} onDismiss={() => setSelection('closed')} wide>
      <div className="stack"><nav className="config-tabs" aria-label="资源来源">
        <button className={`config-tab${view === 'mine' ? ' active' : ''}`} onClick={() => setView('mine')}>我的资源</button>
        <button className={`config-tab${view === 'shared' ? ' active' : ''}`} onClick={() => setView('shared')}>团队共享</button>
      </nav>
      {view === 'mine' ? children(() => setSelection('closed')) : <SharedResources kind={kind} worker={worker} onSelect={(version) => setSelection({ id: version.id })} />}
      <div className="dialog-actions"><button type="button" className="btn" onClick={() => setSelection('closed')}>完成选择</button></div></div>
    </Dialog> : null}
    {typeof selection === 'object' ? <PublicVersionDialog key={selection.id} id={selection.id} worker={worker} agents={agents} onClose={() => { setSelection('closed'); onApplied?.(); }} onVersion={(version) => setSelection({ id: version.id })} /> : null}
  </>;
}

export function AcceptedResourceTags({ kind, worker, agents }: { kind: PublicKind; worker: string; agents?: string[] }) {
  const accepted = useQuery({ queryKey: ['accepted-public-resources', worker], queryFn: () => acceptedPublicResources(worker) });
  const versions = useQuery({ queryKey: ['public-resources', kind], queryFn: () => listPublicVersions(kind) });
  const [viewing, setViewing] = useState<string | null>(null);
  const uses = accepted.data?.items.filter((use) => use.kind === kind) ?? [];
  return <>
    <ErrorBanner error={accepted.error ?? versions.error} />
    {uses.length ? <div className="row">{uses.map((use) => {
      const version = versions.data?.items.find((item) => item.id === use.versionId);
      return <button className="badge" key={`${use.versionId}:${use.target}`} onClick={() => setViewing(use.versionId)}>{version?.name ?? use.versionId} · 公共{version ? ` v${version.version}` : '固定版本'} · {use.target}{version?.withdrawn ? ' · 已下架' : ''}{use.result?.status ? <StatusBadge value={use.result.status} /> : null}</button>;
    })}</div> : null}
    {viewing ? <PublicVersionDialog key={viewing} id={viewing} worker={worker} agents={agents} acceptedResult={uses.find((use) => use.versionId === viewing)?.result} onClose={() => setViewing(null)} onVersion={(version) => setViewing(version.id)} /> : null}
  </>;
}
