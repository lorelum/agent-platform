import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../api/client';
import { ApiError, authedFetch, isRecord, readJson } from '../api/client';
import { Dialog, ErrorBanner, InfoBanner } from '../ui';
import { getContainer, getResidentCandidate, listSkillTemplates } from '../api/endpoints';

type Preview = Schemas['SkillsPreview'];
export function SkillsPanel({ id, running }: { id: string; running: boolean }) {
 const client = useQueryClient();
 const [updating, setUpdating] = useState(false);
 const [updateConfirmed, setUpdateConfirmed] = useState(false);
 const [updateRequest, setUpdateRequest] = useState<{ path: string; init: RequestInit } | null>(null);
 const candidate = useQuery({ queryKey: ['resident-candidate'], queryFn: getResidentCandidate, enabled: updating });
 const templates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates });
 const state = useQuery({ queryKey: ['worker-skills', id], queryFn: async () => readJson<Schemas['WorkerSkills']>(await authedFetch(`/v1/containers/${id}/skills`)), refetchInterval: (query) => {
  const data = query.state.data;
  return data?.operation?.status === 'accepted' || data?.operation?.status === 'dispatched' || data?.initial?.status === 'accepted' || data?.initial?.status === 'dispatched' ? 2000 : false;
 } });
 const [templateId, setTemplateId] = useState('');
 const [reload, setReload] = useState(false);
 const [preview, setPreview] = useState<Preview | null>(null);
 const [error, setError] = useState<unknown>(null);
 const [busy, setBusy] = useState(false);
 const [uncertain, setUncertain] = useState(false);
 const operation = state.data?.operation;
 return <section className="card">
  <h3>共享 Skills</h3>
  <InfoBanner title="显式覆盖；不会自动更新">需要带共享内容卷和 skills 运维代码的运行组合；旧环境先显式更新整组，可能中断 Pod、改变程序并丢失 rootfs 可写层。只保留原有持久卷/身份，不自动搬迁旧 skills。</InfoBanner>
  <button className="btn" disabled={busy} onClick={() => { setUpdating(true); setUpdateConfirmed(false); }}>显式更新完整运行组合 / 接入共享卷</button>
  {state.data?.initial ? <p>首次初始化：{state.data.initial.status} · <code>{state.data.initial.id}</code>。与资源 running 分开；失败/未知不自动重放。</p> : <p>未选择首次模板时不会隐式注入。</p>}
  <p>已确认或可能生效、下次仍负清理责任的目录：{state.data?.directories.join('、') || '无'}</p>
  <select aria-label="Skills 模板" value={templateId} disabled={busy} onChange={(event) => { setTemplateId(event.target.value); setPreview(null); }}><option value="">选择模板（空模板可清理原责任集合）</option>{templates.data?.items.map((template) => <option value={template.id} key={template.id}>{template.name}</option>)}</select>
  <label><input type="checkbox" checked={reload} disabled={busy} onChange={(event) => { setReload(event.target.checked); setPreview(null); }} />注入并 Reload 已安装 Codex/OMP 全部未归档顶层会话</label>
  <button className="btn" disabled={!running || !templateId || busy} onClick={async () => {
   setBusy(true); setError(null);
   try { setPreview(await readJson<Preview>(await authedFetch(`/v1/containers/${id}/skills/preview`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ templateId, reload }) }))); } catch (err) { setError(err); } finally { setBusy(false); }
  }}>预览准确覆盖 / 移除范围</button>
  <button className="btn" onClick={() => void state.refetch()}>刷新操作结果</button>
  {uncertain ? <InfoBanner title="受理或执行结果未知">不会自动重复发送。先刷新结果；需要处理残留时，重新预览并显式确认最新内容。</InfoBanner> : null}
  {error instanceof ApiError && error.status >= 400 && error.status < 500 ? <p>请求被明确拒绝，未受理注入。检查忙状态或运行组合能力，重新预览后再确认。</p> : null}
  <ErrorBanner error={error ?? state.error ?? templates.error} />
  {operation ? <><h4>文件操作：{operation.status}</h4><p><code>{operation.id}</code> · {operation.reason}</p><table className="table"><thead><tr><th>目录</th><th>动作</th><th>文件结果</th><th>原因</th></tr></thead><tbody>{operation.items.map((item) => <tr key={item.directory}><td>{item.directory}</td><td>{item.action}</td><td>{item.status}</td><td>{item.reason}</td></tr>)}</tbody></table>
   <h4>原生 Reload 回执（不代表实际采用）</h4>
   {!operation.reload ? <p>只注入，未主动 Reload。</p> : <NativeResults value={operation.native} />}
   <p>实际采用：平台未验证。新会话可能原生热发现；保留历史也可能保留旧内容。零 turn 会话 Reload 失败如实列出，不自动创建或发消息。</p>
  </> : null}
  {preview ? <Dialog title="确认整目录覆盖与移除" onDismiss={() => setPreview(null)} dismissDisabled={busy}>
   <p>完整替换以下目录，包括同名非托管内容及 Pod 本地新增/修改。不会检测或合并差异，不回滚。</p><ul>{preview.replace.map((directory) => <li key={directory}>替换：{directory}</li>)}{preview.remove.map((directory) => <li key={directory}>移除：{directory}</li>)}</ul>
   <p>内容摘要：<code>{preview.snapshot.digest}</code></p>
   {preview.reload ? <p>会中断本 worker 已安装 Codex/OMP 的全部未归档顶层会话，排除 internal/background/parent-labelled；不重启 Paseo/Pod、不自动续跑。请自行确保无工作任务，期间不要并发创建/归档会话。</p> : <p>只注入，不主动 Reload；不保证阻止原生热发现。</p>}
   <button className="btn btn-danger" disabled={busy} onClick={async () => {
    setBusy(true); setError(null); setUncertain(false);
    try { await readJson(await authedFetch(`/v1/containers/${id}/skills`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ templateId, reload: preview.reload, confirmation: preview.confirmation }) })); setPreview(null); await state.refetch(); }
    catch (err) { setError(err); setUncertain(!(err instanceof ApiError && err.status >= 400 && err.status < 500)); setPreview(null); await state.refetch(); } finally { setBusy(false); }
   }}>确认按此范围注入</button>
  </Dialog> : null}
  {updating ? <Dialog title="更新完整运行组合，不是普通注入" onDismiss={() => setUpdating(false)} dismissDisabled={busy}>
   <p>受理时固定当前完整候选，基座和已选 agent 一起更新；新增共享卷并替换 Pod。程序可能变化、会话中断、rootfs 可写层可能丢失。保留原持久卷与身份，不扫描搬迁 rootfs skills。</p>
   <ErrorBanner error={candidate.error} />
   {candidate.data ? <ul>{[candidate.data.base, ...Object.values(candidate.data.agents)].map((image) => <li key={image.repository}>{image.repository}:{image.tag}</li>)}</ul> : null}
   <p>候选应已验证包含 skills 运维代码和启动链接；更新后仍以实际 inspect 核验，不支持则拒绝注入。</p>
   <button className="btn" disabled={busy} onClick={async () => { setBusy(true); setError(null); try { await readJson(await authedFetch(`/v1/containers/${id}/facts`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' })); } catch (err) { setError(err); } finally { setBusy(false); } }}>旧一体实例：先核实并登记现有事实</button>
   <label><input type="checkbox" checked={updateConfirmed} onChange={(event) => setUpdateConfirmed(event.target.checked)} />我接受程序变化、中断及可写层丢失</label>
   <button className="btn btn-danger" disabled={busy || !updateConfirmed || !candidate.data} onClick={async () => {
    setBusy(true); setError(null);
    try {
     let request = updateRequest;
     if (!request) {
      const current = await getContainer(id);
      const key = crypto.randomUUID();
      request = { path: `/v1/containers/${id}/runtime-update`, init: { method: 'POST', headers: { 'Content-Type': 'application/json', 'Idempotency-Key': key }, body: JSON.stringify({ revision: current.version, maintenance: true }) } };
      setUpdateRequest(request);
     }
     await readJson(await authedFetch(request.path, request.init));
     setUpdateRequest(null); setUpdating(false); void client.invalidateQueries({ queryKey: ['environment', id] }); await state.refetch();
    } catch (err) { if (err instanceof ApiError && err.status >= 400 && err.status < 500) setUpdateRequest(null); setError(err); } finally { setBusy(false); }
   }}>确认更新整组</button>
  </Dialog> : null}
 </section>;
}
function NativeResults({ value }: { value: unknown }) {
 if (!isRecord(value)) return <p>尚未取得 Reload 结果。</p>;
 if (value.incomplete) return <p>结果不完整 / unknown：{String(value.reason)}</p>;
 return <>{Object.entries(value).map(([provider, native]) => {
  if (!isRecord(native)) return null;
  const discovery = isRecord(native.discovery) ? native.discovery : null;
  return <div key={provider}><h5>{provider}：枚举 {String(discovery?.status ?? 'unknown')}</h5><p>{String(discovery?.reason ?? '')}</p><table className="table"><thead><tr><th>会话</th><th>cwd</th><th>Reload ACK</th><th>原因</th></tr></thead><tbody>{Array.isArray(native.sessions) ? native.sessions.filter(isRecord).map((session) => <tr key={String(session.agentId)}><td>{String(session.agentId)}</td><td>{String(session.cwd)}</td><td>{String(session.status)}</td><td>{String(session.reason ?? '')}</td></tr>) : null}</tbody></table></div>;
 })}</>;
}
