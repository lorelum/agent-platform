import { useRef, useState } from 'react';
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
  SelectMenu,
  StatusBadge,
} from '../../shared/ui';
import { listAllContainers } from '../environments/api';
import { listNativePlugins } from './plugins-api';
import { SkillFiles } from './SkillDetail';
import { listInstructions } from './instructions-api';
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

export default function PublicLibrary() {
  const [params, setParams] = useSearchParams();
  const rawKind = params.get('kind');
  const kind: PublicKind = rawKind === 'plugin' || rawKind === 'skill' || rawKind === 'instruction' ? rawKind : 'mcp';
  const versions = useQuery({ queryKey: ['public-resources', kind], queryFn: () => listPublicVersions(kind) });
  const [publishing, setPublishing] = useState(false);
  const id = params.get('version');
  function show(version: PublicVersionSummary) {
    setParams((current) => {
      const next = new URLSearchParams(current);
      next.set('kind', version.kind);
      next.set('version', version.id);
      return next;
    });
  }
  return (
    <div className="page">
      <div className="page-head">
        <h1>公共资源库</h1>
        <button className="btn btn-primary" onClick={() => setPublishing(true)}>
          发布私人资源
        </button>
      </div>
      <p className="muted">
        当前实例登录用户共享。公共发布版本不随私人编辑变化；复制后归自己所有。检查更新只读，始终显式选择确切版本。
      </p>
      <nav className="config-tabs" aria-label="公共资源类型">
        {Object.entries(publicLabels).map(([key, label]) => (
          <button
            className={`config-tab${kind === key ? ' active' : ''}`}
            key={key}
            aria-current={kind === key ? 'page' : undefined}
            onClick={() => setParams((current) => {
              const next = new URLSearchParams(current);
              next.set('kind', key);
              next.delete('version');
              return next;
            })}
          >
            {label}
          </button>
        ))}
      </nav>
      <div className="toolbar">
        <button className="btn" disabled={versions.isFetching} onClick={() => void versions.refetch()}>
          刷新版本
        </button>
      </div>
      <ErrorBanner error={versions.error} />
      {versions.isPending ? (
        <Loading />
      ) : !versions.data?.items.length ? (
        <EmptyState icon="package">
          <strong>暂无公共版本</strong>
          <p>从自己的资源发布一份独立版本。</p>
        </EmptyState>
      ) : (
        <div className="table-scroll">
          <table className="table">
            <thead>
              <tr>
                <th>资源</th>
                <th>作者</th>
                <th>版本</th>
                <th>发布</th>
                <th>状态</th>
              </tr>
            </thead>
            <tbody>
              {versions.data.items.map((version) => (
                <tr key={version.id}>
                  <td>
                    <button className="config-name" onClick={() => show(version)}>
                      {version.name}
                    </button>
                  </td>
                  <td>{version.author}</td>
                  <td>v{version.version}</td>
                  <td>{version.publishedAt}</td>
                  <td>{version.withdrawn ? '已下架（仅追溯）' : '可选用'}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {publishing ? (
        <PublishDialog
          key={kind}
          kind={kind}
          onClose={() => setPublishing(false)}
          onPublished={(version) => {
            setPublishing(false);
            show(version);
            void versions.refetch();
          }}
        />
      ) : null}
      {id ? <PublicVersionDialog key={id} id={id} onClose={() => setParams((current) => {
        const next = new URLSearchParams(current);
        next.delete('version');
        return next;
      })} onVersion={show} /> : null}
    </div>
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
  onClose,
  onVersion,
}: {
  id: string;
  worker?: string;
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
                  <button className="btn btn-primary" disabled={busy} onClick={() => setMode('apply')}>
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
              <ApplyPublic version={v} worker={worker} onBusy={setBusy} />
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
  onBusy,
}: {
  version: PublicVersion;
  worker?: string;
  onBusy: (busy: boolean) => void;
}) {
  const [params] = useSearchParams();
  const environments = useQuery({
    queryKey: ['containers', 'public-resource-targets'],
    queryFn: listAllContainers,
    enabled: !worker,
  });
  const [selected, setSelected] = useState(worker ?? '');
  const [agent, setAgent] = useState<'codex' | 'omp'>(version.plugin?.agent ?? version.instruction?.agent ?? 'codex');
  const [reload, setReload] = useState(false);
  const [binding, setBinding] = useState<Binding>({});
  const [preview, setPreview] = useState<Schemas['PublicApplyPreview'] | null>(null);
  const [result, setResult] = useState<Schemas['PublicApplyResult'] | null>(null);
  const [native, setNative] = useState<Schemas['NativePluginInventory'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const writing = useRef(false);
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
            options={[
              { value: 'codex', label: 'Codex' },
              { value: 'omp', label: 'OMP' },
            ]}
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
          <Link to={`/environments/${selected}?tab=plugins${params.get('scope') === 'management' ? '&scope=management' : ''}`}>查看环境装配与原生结果</Link>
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

export function PublicResourcesPanel({ id, running }: { id: string; running: boolean }) {
  const accepted = useQuery({
    queryKey: ['accepted-public-resources', id],
    queryFn: () => acceptedPublicResources(id),
  });
  const versions = useQuery({ queryKey: ['public-resources'], queryFn: () => listPublicVersions() });
  const [selected, setSelected] = useState('');
  const [viewing, setViewing] = useState<string | null>(null);
  return (
    <section className="card env-apply">
      <div className="section-head">
        <h3>公共资源装配</h3>
        <button
          className="btn btn-small"
          onClick={() => {
            void accepted.refetch();
            void versions.refetch();
          }}
        >
          刷新受理记录
        </button>
      </div>
      <p className="muted">公共定义、环境已接受选择、实际原生生效是不同状态。这里只在显式确认后变更，不自动升级。</p>
      <ErrorBanner error={accepted.error ?? versions.error} />
      {(accepted.data?.items ?? []).map((use) => {
        const version = versions.data?.items.find((item) => item.id === use.versionId);
        return (
          <div className="config-field-row" key={`${use.kind}:${use.target}`}>
            <button className="config-name" onClick={() => setViewing(use.versionId)}>
              {version?.name ?? use.versionId} · v{version?.version ?? '?'} · {use.target}
              {version?.withdrawn ? '（已下架；已接受内容保留）' : ''}
            </button>
            {use.result?.status ? (
              <PublicResult result={use.result} />
            ) : (
              <span className="muted">已接受选择；运行效果另行确认</span>
            )}
          </div>
        );
      })}
      <div className="form-row">
        <SelectMenu
          ariaLabel="选用公共资源"
          value={selected}
          onChange={setSelected}
          searchable
          disabled={!running}
          options={(versions.data?.items ?? [])
            .filter((v) => !v.withdrawn)
            .map((v) => ({
              value: v.id,
              label: `${publicLabels[v.kind]} · ${v.name} · v${v.version}`,
              note: v.author,
            }))}
        />
        <button className="btn" disabled={!running || !selected} onClick={() => setViewing(selected)}>
          查看与选用
        </button>
      </div>
      <Link to="/public-resources">浏览公共资源库</Link>
      {viewing ? (
        <PublicVersionDialog
          key={viewing}
          id={viewing}
          worker={id}
          onClose={() => {
            setViewing(null);
            void accepted.refetch();
          }}
          onVersion={(version) => setViewing(version.id)}
        />
      ) : null}
    </section>
  );
}

type InitialProps = {
  agents: ('codex' | 'omp')[];
  skillID: string;
  onSkill: (id: string, confirmation: string) => void;
  instructions: NonNullable<Schemas['CreateContainerRequest']['instructions']>;
  onInstructions: (value: NonNullable<Schemas['CreateContainerRequest']['instructions']>) => void;
  mcp: Schemas['MCPSelection'][];
  onMCP: (value: Schemas['MCPSelection'][]) => void;
};
export function InitialPublicResources(props: InitialProps) {
  const versions = useQuery({ queryKey: ['public-resources'], queryFn: () => listPublicVersions() });
  const [selected, setSelected] = useState('');
  const [error, setError] = useState<unknown>(null);
  const detail = useQuery({
    queryKey: ['public-version', selected],
    queryFn: () => getPublicVersion(selected),
    enabled: !!selected,
  });
  return (
    <div className="stack">
      <h3>首次公共资源装配</h3>
      <p className="muted">可直接选择 Skill、用户指令和 MCP；Plugin 在环境运行后显式安装。</p>
      <SelectMenu
        ariaLabel="首次公共资源"
        value={selected}
        onChange={(value) => {
          setSelected(value);
          setError(null);
        }}
        searchable
        options={[
          { value: '', label: '选择公共版本' },
          ...(versions.data?.items ?? [])
            .filter((v) => !v.withdrawn && v.kind !== 'plugin')
            .map((v) => ({ value: v.id, label: `${publicLabels[v.kind]} · ${v.name} · v${v.version}` })),
        ]}
      />
      <ErrorBanner error={error ?? versions.error ?? detail.error} />
      {detail.data ? (
        <InitialPublicChoice
          key={`${selected}:${props.agents.join(',')}`}
          version={detail.data}
          {...props}
          onError={setError}
        />
      ) : null}
      {props.skillID ? (
        <div>
          公共 Skill：{props.skillID}
          <button className="btn btn-small" onClick={() => props.onSkill('', '')}>
            移除
          </button>
        </div>
      ) : null}
      {props.instructions
        .filter((v) => v.configId.startsWith('public-'))
        .map((v) => (
          <div key={v.configId}>
            公共指令：{v.configId}
            <button
              className="btn btn-small"
              onClick={() => props.onInstructions(props.instructions.filter((item) => item.configId !== v.configId))}
            >
              移除
            </button>
          </div>
        ))}
      {props.mcp
        .filter((v) => v.sourceId.startsWith('public-'))
        .map((v) => (
          <div key={v.sourceId}>
            公共 MCP：{v.sourceId} · {v.agents.join(', ')}
            <button
              className="btn btn-small"
              onClick={() => props.onMCP(props.mcp.filter((item) => item.sourceId !== v.sourceId))}
            >
              移除
            </button>
          </div>
        ))}
    </div>
  );
}
function InitialPublicChoice({
  version,
  onError,
  ...props
}: InitialProps & { version: PublicVersion; onError: (error: unknown) => void }) {
  const client = useQueryClient();
  const privateInstructions = useQuery({
    queryKey: ['instructions'],
    queryFn: listInstructions,
    enabled: version.kind === 'instruction',
  });
  const [binding, setBinding] = useState<Binding>({});
  const [agent, setAgent] = useState<'codex' | 'omp'>(version.instruction?.agent ?? props.agents[0] ?? 'codex');
  const [busy, setBusy] = useState(false);
  const selected =
    version.kind === 'skill'
      ? props.skillID === version.id
      : version.kind === 'instruction'
        ? props.instructions.some((v) => v.configId === version.id)
        : props.mcp.some((v) => v.sourceId === version.id);
  return (
    <fieldset className="form-fields stack" disabled={busy}>
      <PublicContent version={version} />
      {version.mcp ? (
        <>
          <SelectMenu
            ariaLabel="首次 MCP 目标 Agent"
            value={agent}
            onChange={(value) => {
              if (value === 'codex' || value === 'omp') setAgent(value);
            }}
            options={props.agents.map((value) => ({ value, label: value }))}
          />
          <PublicBindings source={version.mcp} value={binding} onChange={setBinding} />
        </>
      ) : null}
      <button
        className="btn"
        disabled={
          selected ||
          !bindingComplete(version, binding) ||
          !props.agents.length ||
          (!!version.instruction && !props.agents.includes(version.instruction.agent))
        }
        onClick={async () => {
          setBusy(true);
          onError(null);
          try {
            if (version.kind === 'mcp')
              props.onMCP([
                ...props.mcp.filter((v) => v.sourceId !== version.id),
                { sourceId: version.id, agents: [agent], binding },
              ]);
            else {
              const preview = await readJson<Schemas['PublicApplyPreview']>(
                await authedFetch(`/v1/public-resources/${version.id}/initial-preview`, { method: 'POST' }),
              );
              if (version.kind === 'skill') props.onSkill(version.id, preview.confirmation);
              else if (version.instruction) {
                const retained = props.instructions.filter((selection) => {
                  const previousAgent =
                    privateInstructions.data?.items.find((v) => v.id === selection.configId)?.agent ??
                    client.getQueryData<PublicVersion>(['public-version', selection.configId])?.instruction?.agent;
                  return previousAgent !== version.instruction?.agent;
                });
                props.onInstructions([...retained, { configId: version.id, confirmation: preview.confirmation }]);
              }
            }
          } catch (err) {
            onError(err);
          } finally {
            setBusy(false);
          }
        }}
      >
        {selected ? '已选择此公共版本' : '确认首次装配此公共版本'}
      </button>
    </fieldset>
  );
}
