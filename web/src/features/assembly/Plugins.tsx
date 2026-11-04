import { useEffect, useRef, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { ApiError } from '../../api/client';
import { Dialog, EmptyState, ErrorBanner, Icon, Loading, SelectMenu } from '../../shared/ui';
import { listAllContainers } from '../environments/api';
import { applyNativePlugin, listNativePlugins, reviewNativeHook } from './plugins-api';
import type { Agent, NativeHookReview, NativePluginInventory, NativePluginRequest, NativePluginResult } from './plugins-api';
import './config-pages.css';
import './plugins.css';

const actionLabels = { 'source-add': '添加来源', 'source-remove': '移除来源', install: '原生安装', uninstall: '原生卸载', trust: '信任 Hook', untrust: '撤销信任' };
const resultLabels = { completed: '已完成', partial: '原生操作完成 · 持久化未知', unknown: '结果未知', failed: '失败' };
const nativeLabels = { succeeded: '已确认', failed: '失败', unknown: '未知' };
type PluginDraft = Omit<NativePluginRequest, 'confirmed'> & { confirmed: false };

export default function Plugins({ hooks = false }: { hooks?: boolean }) {
  const environments = useQuery({ queryKey: ['containers', 'native-plugin-targets'], queryFn: listAllContainers });
  const [worker, setWorker] = useState('');
  const [agent, setAgent] = useState<Agent>('codex');
  const workers = (environments.data ?? []).filter((item) => item.status === 'running');
  const target = workers.find((item) => item.id === worker);
  const agents = (['codex', 'omp'] as const).filter((value) => target?.agents?.includes(value));
  const selectedAgent = agents.includes(agent) ? agent : agents[0];
  return <div className="page stack">
    <div className="page-head"><h2>{hooks ? 'Hook' : 'Plugin'}</h2><span className="badge">用户范围 · user</span></div>
    <div className="toolbar">
      <SelectMenu ariaLabel="Worker" value={target?.id ?? ''} placeholder="选择运行中的 Worker" searchable options={workers.map((item) => ({ value: item.id, label: `${item.name} · ${item.id}`, searchText: `${item.name} ${item.id}` }))} onChange={setWorker} />
      <SelectMenu ariaLabel="已安装 Agent" value={selectedAgent ?? ''} placeholder="无已确认安装的 Agent" disabled={!agents.length} options={agents.map((value) => ({ value, label: value === 'codex' ? 'Codex' : 'OMP' }))} onChange={(value) => { if (value === 'codex' || value === 'omp') setAgent(value); }} />
      <button type="button" className="btn btn-ghost btn-icon-only" aria-label="刷新 Worker" disabled={environments.isFetching} onClick={() => void environments.refetch()}><Icon name="refresh" size={14} /></button>
    </div>
    <ErrorBanner error={environments.error} />
    {environments.isPending ? <Loading /> : !target || !selectedAgent ? <EmptyState icon="layers"><strong>{target ? '未确认安装 Codex / OMP' : '请选择 Worker'}</strong></EmptyState> : <Target key={`${worker}:${selectedAgent}:${hooks}`} worker={worker} workerName={target.name} agent={selectedAgent} hooks={hooks} />}
  </div>;
}

function Target({ worker, workerName, agent, hooks }: { worker: string; workerName: string; agent: Agent; hooks: boolean }) {
  const inventory = useQuery({ queryKey: ['native-plugins', worker, agent], queryFn: () => listNativePlugins(worker, agent), refetchOnWindowFocus: false });
  const [request, setRequest] = useState<PluginDraft | null>(null);
  const [review, setReview] = useState<NativeHookReview | null>(null);
  const [reviewing, setReviewing] = useState(false);
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<NativePluginResult | null>(null);
  const [error, setError] = useState<unknown>(null);
  const active = useRef(true);
  const reviewSequence = useRef(0);
  const writing = useRef(false);
  useEffect(() => { active.current = true; return () => { active.current = false; reviewSequence.current++; }; }, []);
  const locked = busy || reviewing || !!inventory.data?.busy || inventory.isFetching || !inventory.isSuccess;
  const data = inventory.data;

  function open(value: PluginDraft) {
    setRequest(value); setReview(null); setError(null);
  }
  function dismiss() {
    if (writing.current) return;
    reviewSequence.current++; setReviewing(false); setRequest(null); setReview(null); setError(null);
  }
  async function inspect(hook: NativePluginInventory['hooks'][number]) {
    if (locked || !hook.currentHash) return;
    const sequence = ++reviewSequence.current;
    setReviewing(true); setError(null); setReview(null);
    setRequest({ action: 'trust', key: hook.key, currentHash: hook.currentHash, confirmed: false });
    try {
      const value = await reviewNativeHook(worker, agent, hook.key, hook.currentHash);
      if (!active.current || sequence !== reviewSequence.current) return;
      if (value.key !== hook.key || value.currentHash !== hook.currentHash) throw new Error('原生 Hook 已变化，请刷新。');
      setReview(value);
    } catch (err) { if (active.current && sequence === reviewSequence.current) setError(err); }
    finally { if (active.current && sequence === reviewSequence.current) setReviewing(false); }
  }
  async function apply() {
    if (!request || locked || writing.current || (request.action === 'trust' && !review)) return;
    const value: NativePluginRequest = request.action === 'source-add'
      ? { action: 'source-add', target: request.target?.trim(), confirmed: false }
      : { ...request, action: request.action, target: request.target?.trim(), confirmed: true };
    writing.current = true; setBusy(true); setError(null); setResult(null);
    try {
      const next = await applyNativePlugin(worker, agent, value);
      if (active.current) { setResult(next); setRequest(null); setReview(null); }
    } catch (err) {
      if (active.current) {
        const rejected = err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408;
        setResult({ status: rejected ? 'failed' : 'unknown', native: rejected ? 'failed' : 'unknown', persistence: 'unknown', reason: rejected ? err.message : '请求结果未确认', effect: 'new-session' });
        setRequest(null); setReview(null);
      }
    } finally {
      writing.current = false;
      if (active.current) { setBusy(false); void inventory.refetch(); }
    }
  }

  return <>
    <div className="section-head"><span className="mono">{workerName} · {worker} · {agent} · user</span><button type="button" className="btn btn-ghost btn-small" disabled={busy || inventory.isFetching} onClick={() => void inventory.refetch()}><Icon name="refresh" size={14} />刷新原生清单</button></div>
    <ErrorBanner error={inventory.error} />
    {result ? <div className="card stack" role="status"><strong>{resultLabels[result.status]}</strong><div className="row"><span>原生操作：{nativeLabels[result.native]}</span><span>持久化：{result.persistence === 'succeeded' ? '已确认' : '未知'}</span><span>生效边界：新会话</span></div>{result.reason ? <code>{result.reason}</code> : null}</div> : null}
    {inventory.isPending ? <Loading /> : !data ? null : <>
      {data.busy ? <span className="badge">原生写操作进行中</span> : null}
      {data.reason ? <code>{data.reason}</code> : null}
      {hooks ? <section className="card stack"><div className="section-head"><h3>已安装 Plugin 的 Hook</h3><span className="badge">发现：{data.hookDiscovery === 'succeeded' ? '已完成' : '未知'}</span></div>
        <div className="table-scroll"><table className="table"><thead><tr><th>Plugin / 原生来源</th><th>事件 / 命令</th><th>信任 / 启用</th><th>注册 / 执行</th><th aria-label="操作" /></tr></thead><tbody>
          {data.hooks.map((hook) => <tr key={hook.key}><td><strong>{hook.pluginId}</strong><div className="mono">{hook.source}</div><div className="mono">{hook.sourcePath}</div><div className="mono">{hook.key}</div></td><td>{hook.eventName === 'dynamic' ? '动态入口' : hook.eventName}<div className="mono">{hook.command ?? '—'}</div></td><td>{hook.trustStatus}<div>{hook.enabled === undefined ? '启用状态未知' : hook.enabled ? '启用' : '停用'}</div></td><td>注册：{hook.registration === 'unknown' ? '未知' : hook.registration}<div>执行：{hook.execution === 'unknown' ? '未知' : hook.execution}</div></td><td><div className="row">{agent === 'codex' ? <><button type="button" className="btn btn-small" disabled={locked || !hook.currentHash} onClick={() => void inspect(hook)}>审阅并信任</button><button type="button" className="btn btn-ghost btn-small config-danger" disabled={locked || !hook.currentHash} onClick={() => open({ action: 'untrust', key: hook.key, currentHash: hook.currentHash, confirmed: false })}>撤销信任</button></> : null}</div></td></tr>)}
        </tbody></table></div>{!data.hooks.length ? <EmptyState icon="code"><strong>{data.hookDiscovery === 'succeeded' ? '暂无 Hook' : 'Hook 清单未知'}</strong></EmptyState> : null}
      </section> : <>
        <section className="card stack"><div className="section-head"><h3>原生来源</h3><button type="button" className="btn btn-small" disabled={locked} onClick={() => open({ action: 'source-add', target: '', confirmed: false })}><Icon name="plus" size={14} />添加来源</button></div><div className="table-scroll"><table className="table"><thead><tr><th>名称</th><th>来源 / 路径</th><th aria-label="操作" /></tr></thead><tbody>{data.sources.map((source) => <tr key={`${source.name}:${source.source}`}><td>{source.name}</td><td className="mono">{source.source}{source.path ? <div>{source.path}</div> : null}</td><td className="table-actions"><button type="button" className="btn btn-ghost btn-small config-danger" disabled={locked} onClick={() => open({ action: 'source-remove', target: source.name, confirmed: false })}>移除来源</button></td></tr>)}</tbody></table></div>{!data.sources.length ? <EmptyState icon="layers"><strong>暂无来源</strong></EmptyState> : null}</section>
        <section className="card stack"><div className="section-head"><h3>已安装 Plugin</h3><button type="button" className="btn btn-primary btn-small" disabled={locked} onClick={() => open({ action: 'install', target: '', confirmed: false })}><Icon name="plus" size={14} />原生安装</button></div><div className="table-scroll"><table className="table"><thead><tr><th>名称 / ID</th><th>来源 / 路径</th><th>版本 / 启用</th><th>范围 / 状态路径</th><th aria-label="操作" /></tr></thead><tbody>{data.plugins.map((plugin) => <tr key={plugin.id}><td><strong>{plugin.name}</strong><div className="mono">{plugin.id}</div></td><td className="mono">{plugin.source}{plugin.path ? <div>{plugin.path}</div> : null}</td><td>{plugin.version ?? '—'}<div>{plugin.enabled === undefined ? '启用状态未知' : plugin.enabled ? '启用' : '停用'}</div></td><td>{plugin.scope}<div>{plugin.recovery === 'persistent' ? '持久角色路径' : '路径恢复未知'}</div></td><td className="table-actions"><button type="button" className="btn btn-ghost btn-small config-danger" disabled={locked} onClick={() => open({ action: 'uninstall', target: plugin.id, confirmed: false })}>原生卸载</button></td></tr>)}</tbody></table></div>{!data.plugins.length ? <EmptyState icon="layers"><strong>暂无已安装 Plugin</strong></EmptyState> : null}</section>
      </>}
    </>}
    {request ? <Dialog title={actionLabels[request.action]} onDismiss={dismiss} dismissDisabled={busy} wide={request.action === 'trust'}><form className="stack" onSubmit={(event) => { event.preventDefault(); void apply(); }}>
      <dl className="plugin-facts"><dt>Worker</dt><dd>{workerName} · <code>{worker}</code></dd><dt>Agent / 范围</dt><dd>{agent} / user</dd><dt>生效边界</dt><dd>新会话</dd></dl>
      {request.action === 'source-add' || request.action === 'install' ? <label className="form-field"><span>{request.action === 'source-add' ? '来源（仅登记，不安装）' : '原生 Plugin 标识'}</span><input required className="mono" autoComplete="off" disabled={busy} value={request.target ?? ''} onChange={(event) => setRequest({ ...request, target: event.target.value })} /></label> : <dl className="plugin-facts"><dt>原生目标</dt><dd className="mono">{request.target ?? request.key}</dd>{request.currentHash ? <><dt>原生 currentHash</dt><dd className="mono">{request.currentHash}</dd></> : null}</dl>}
      {request.action === 'install' ? <dl className="plugin-facts"><dt>执行权限</dt><dd>第三方原生代码 · Worker 用户权限</dd><dt>Hook 信任</dt><dd>{agent === 'codex' ? 'Codex 原生 Hook 审阅与信任' : 'OMP 无逐 Hook 信任控制'}</dd><dt>信任边界</dt><dd>原生第三方 Plugin；非平台安全认证</dd></dl> : null}
      {request.action === 'trust' ? <>
        {reviewing ? <Loading /> : review ? <><dl className="plugin-facts"><dt>Plugin</dt><dd>{review.pluginId}</dd><dt>原生来源</dt><dd className="mono">{review.sourcePath}</dd><dt>原生命令</dt><dd className="mono">{review.command ?? '—'}</dd><dt>源内容</dt><dd>{review.contentComplete ? '完整' : '不完整'}</dd><dt>执行权限</dt><dd>第三方原生 Hook · Worker 用户权限 · 非沙箱</dd><dt>信任边界</dt><dd>原生 key / currentHash；非平台安全认证</dd><dt>指纹范围</dt><dd>原生指纹；不保证覆盖运行时产物</dd></dl>{review.files.map((file, index) => <details key={`${file.path}:${index}`} open><summary className="mono">{file.path}</summary><pre className="plugin-source mono">{file.content}</pre></details>)}</> : null}
      </> : null}
      <ErrorBanner error={error} />
      <div className="dialog-actions"><button type="button" className="btn" disabled={busy} onClick={dismiss}>取消</button><button type="submit" className="btn btn-primary" disabled={locked || ((request.action === 'install' || request.action === 'source-add') && !request.target?.trim()) || (request.action === 'trust' && !review)}>{busy ? '处理中…' : actionLabels[request.action]}</button></div>
    </form></Dialog> : null}
  </>;
}
