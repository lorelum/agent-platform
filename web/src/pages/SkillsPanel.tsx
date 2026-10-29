import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../api/client';
import { ApiError, authedFetch, isRecord, readJson } from '../api/client';
import { Dialog, ErrorBanner, Icon, SelectMenu } from '../ui';
import { getContainer, getResidentCandidate, listSkillTemplates } from '../api/endpoints';
import './skills.css';

type Preview = Schemas['SkillsPreview'];
const labels: Record<string, string> = {
  accepted: '已受理', dispatched: '执行中', completed: '已完成', partial: '部分失败',
  unknown: '结果未知', failed: '失败', succeeded: '成功', superseded: '已替代',
  replace: '替换', remove: '移除', skipped: '已跳过',
};
function label(value: string) { return labels[value] ?? value; }

export function SkillsPanel({ id, running, lockedTemplate }: { id: string; running: boolean; lockedTemplate?: Schemas['SkillTemplate'] }) {
  const client = useQueryClient();
  const [updating, setUpdating] = useState(false);
  const [updateConfirmed, setUpdateConfirmed] = useState(false);
  const [updateRequest, setUpdateRequest] = useState<{ path: string; init: RequestInit } | null>(null);
  const candidate = useQuery({ queryKey: ['resident-candidate'], queryFn: getResidentCandidate, enabled: updating });
  const templates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates, enabled: !lockedTemplate });
  const state = useQuery({
    queryKey: ['worker-skills', id],
    queryFn: async () => readJson<Schemas['WorkerSkills']>(await authedFetch(`/v1/containers/${id}/skills`)),
    refetchInterval: (query) => {
      const data = query.state.data;
      return data?.operation?.status === 'accepted' || data?.operation?.status === 'dispatched' || data?.initial?.status === 'accepted' || data?.initial?.status === 'dispatched' ? 2000 : false;
    },
  });
  const [selectedTemplate, setSelectedTemplate] = useState('');
  const templateId = lockedTemplate?.id ?? selectedTemplate;
  const [reload, setReload] = useState(false);
  const [preview, setPreview] = useState<Preview | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [uncertain, setUncertain] = useState(false);
  const operation = state.data?.operation;
  return <section className={lockedTemplate ? 'skill-panel stack' : 'card skill-panel stack'}>
    <div className="section-head">
      <h3>{lockedTemplate ? '注入设置' : 'Skill'}</h3>
      <button className="btn btn-ghost btn-icon-only" aria-label="刷新注入结果" title="刷新" disabled={busy || state.isFetching} onClick={() => void state.refetch()}><Icon name="refresh" size={15} /></button>
    </div>
    <div className="skill-controls">
      {!lockedTemplate ? <div className="form-field"><span>模板</span><SelectMenu ariaLabel="Skill 模板" value={selectedTemplate} disabled={busy} onChange={(value) => { setSelectedTemplate(value); setPreview(null); }} placeholder="选择模板" options={(templates.data?.items ?? []).map((item) => ({ value: item.id, label: item.name }))} /></div> : null}
      <label className="skill-check"><input type="checkbox" checked={reload} disabled={busy} onChange={(event) => { setReload(event.target.checked); setPreview(null); }} />重载会话</label>
      <button className="btn btn-primary" disabled={!running || !templateId || busy} onClick={async () => {
        setBusy(true); setError(null);
        try { setPreview(await readJson<Preview>(await authedFetch(`/v1/containers/${id}/skills/preview`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ templateId, reload }) }))); }
        catch (err) { setError(err); } finally { setBusy(false); }
      }}>{busy ? '处理中…' : '预览注入'}</button>
    </div>
    {uncertain ? <p role="status" className="muted">结果未知，请刷新确认后再操作。</p> : null}
    <ErrorBanner error={(updating ? null : error) ?? state.error ?? templates.error} />
    {state.data?.initial && state.data.initial.status !== 'completed' ? <p className="muted">首次注入 · {label(state.data.initial.status)}</p> : null}
    {operation ? <details className="skill-results" open={operation.status !== 'completed'}>
      <summary>最近注入 <span className="badge">{label(operation.status)}</span></summary>
      {operation.reason ? <p className="muted">{operation.reason}</p> : null}
      <div className="table-scroll"><table className="table"><thead><tr><th>Skill 目录</th><th>操作</th><th>文件写入</th><th>详情</th></tr></thead><tbody>{operation.items.map((item) => <tr key={item.directory}><td><code>{item.directory}</code></td><td>{label(item.action)}</td><td>{label(item.status)}</td><td>{item.reason || '—'}</td></tr>)}</tbody></table></div>
      {operation.reload ? <div className="stack"><h4>会话重载回执</h4><NativeResults value={operation.native} /></div> : null}
    </details> : <p className="muted">尚未注入</p>}
    {state.data?.directories.length ? <details className="skill-results"><summary>管理范围 · {state.data.directories.length} 个目录</summary><div className="skill-members">{state.data.directories.map((directory) => <code className="badge" key={directory}>{directory}</code>)}</div></details> : null}
    {!lockedTemplate ? <details className="skill-results"><summary>环境维护</summary><button className="btn" disabled={busy} onClick={() => { setUpdating(true); setUpdateConfirmed(false); }}>更新运行组合</button></details> : null}

    {preview ? <Dialog title="确认注入" onDismiss={() => setPreview(null)} dismissDisabled={busy}><div className="stack">
      <p>将覆盖同名 Skill 的本地修改，并移除下列未选中的 Skill。</p>
      <div className="skill-change-grid"><div><h4>替换 · {preview.replace.length}</h4><ul>{preview.replace.map((directory) => <li key={directory}><code>{directory}</code></li>)}</ul></div><div><h4>移除 · {preview.remove.length}</h4><ul>{preview.remove.map((directory) => <li key={directory}><code>{directory}</code></li>)}</ul></div></div>
      {preview.reload ? <p>同时重载相关 Agent 的全部未归档主会话，会中断当前任务。</p> : null}
      <div className="skill-actions"><button className="btn" disabled={busy} onClick={() => setPreview(null)}>取消</button><button className="btn btn-danger" disabled={busy} onClick={async () => {
        setBusy(true); setError(null); setUncertain(false);
        try { await readJson(await authedFetch(`/v1/containers/${id}/skills`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ templateId, reload: preview.reload, confirmation: preview.confirmation }) })); setPreview(null); await state.refetch(); }
        catch (err) { setError(err); setUncertain(!(err instanceof ApiError && err.status >= 400 && err.status < 500)); setPreview(null); await state.refetch(); }
        finally { setBusy(false); }
      }}>确认注入</button></div>
    </div></Dialog> : null}

    {updating ? <Dialog title="更新运行组合" onDismiss={() => setUpdating(false)} dismissDisabled={busy}><div className="stack">
      <p>更新基座和 Agent 并重建环境；保留持久数据和身份，未持久化的文件将丢失。</p>
      <ErrorBanner error={error ?? candidate.error} />
      {candidate.data ? <ul className="skill-file-list">{[candidate.data.base, ...Object.values(candidate.data.agents)].map((image) => <li key={image.repository}><code>{image.repository}</code><span className="muted">{image.tag}</span></li>)}</ul> : null}
      <details className="skill-results"><summary>旧环境迁移</summary><button className="btn" disabled={busy} onClick={async () => {
        setBusy(true); setError(null);
        try { await readJson(await authedFetch(`/v1/containers/${id}/facts`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' })); }
        catch (err) { setError(err); } finally { setBusy(false); }
      }}>登记现有环境</button></details>
      <label className="skill-check"><input type="checkbox" checked={updateConfirmed} onChange={(event) => setUpdateConfirmed(event.target.checked)} />我确认中断会话，并接受未持久化文件丢失</label>
      <div className="skill-actions"><button className="btn" disabled={busy} onClick={() => setUpdating(false)}>取消</button><button className="btn btn-danger" disabled={busy || !updateConfirmed || !candidate.data} onClick={async () => {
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
        } catch (err) { if (err instanceof ApiError && err.status >= 400 && err.status < 500) setUpdateRequest(null); setError(err); }
        finally { setBusy(false); }
      }}>确认更新</button></div>
    </div></Dialog> : null}
  </section>;
}

function NativeResults({ value }: { value: unknown }) {
  if (!isRecord(value)) return <p className="muted">未取得回执</p>;
  if (value.incomplete) return <p role="status">回执不完整 · {String(value.reason)}</p>;
  return <>{Object.entries(value).map(([provider, native]) => {
    if (!isRecord(native)) return null;
    const discovery = isRecord(native.discovery) ? native.discovery : null;
    return <div key={provider}><div className="section-head"><h5>{provider}</h5><span className="badge">{label(String(discovery?.status ?? 'unknown'))}</span></div>{discovery?.reason ? <p className="muted">{String(discovery.reason)}</p> : null}<div className="table-scroll"><table className="table"><thead><tr><th>会话</th><th>工作目录</th><th>回执</th><th>详情</th></tr></thead><tbody>{Array.isArray(native.sessions) ? native.sessions.filter(isRecord).map((session) => <tr key={String(session.agentId)}><td>{String(session.agentId)}</td><td>{String(session.cwd)}</td><td>{label(String(session.status))}</td><td>{String(session.reason ?? '—')}</td></tr>) : null}</tbody></table></div></div>;
  })}</>;
}
