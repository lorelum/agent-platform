import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, isRecord, readJson } from '../../api/client';
import { Dialog, ErrorBanner, Icon, SelectMenu, StatusBadge, statusLabel } from '../../shared/ui';
import { listSkillTemplates } from './skills-api';
import './skills.css';
import './config-pages.css';

type Preview = Schemas['SkillsPreview'];
function label(value: string) {
  if (value === 'replace') return '写入/覆盖';
  if (value === 'remove') return '移除';
  return statusLabel(value);
}

export function SkillsPanel({ id, running, lockedTemplate }: { id: string; running: boolean; lockedTemplate?: Schemas['SkillTemplate'] }) {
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
  const [preview, setPreview] = useState<Preview | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [uncertain, setUncertain] = useState(false);
  const operation = state.data?.operation;
  return <section className={lockedTemplate ? 'skill-panel stack' : 'card skill-panel stack'}>
    <div className="section-head">
      <h3>{lockedTemplate ? '注入设置' : 'Skill'}</h3>
      <button type="button" className="btn btn-ghost btn-small" disabled={busy || state.isFetching} onClick={() => void state.refetch()}><Icon name="refresh" size={14} className={state.isFetching ? 'spin' : undefined} /> 刷新状态</button>
    </div>
    <div className="assembly-controls">
    {!lockedTemplate ? <div className="form-field"><span>模板</span><SelectMenu ariaLabel="skill 模板" value={selectedTemplate} disabled={busy} onChange={(value) => { setSelectedTemplate(value); setPreview(null); }} placeholder="选择模板" searchable searchPlaceholder="搜索名称或 ID" options={(templates.data?.items ?? []).map((item) => ({ value: item.id, label: item.name, searchText: `${item.name} ${item.id}`, note: `v${item.revision}` }))} /></div> : null}
    <div className="skill-actions">
      <button className="btn btn-primary" disabled={!running || !templateId || busy} onClick={async () => {
        setBusy(true); setError(null);
        try { setPreview(await readJson<Preview>(await authedFetch(`/v1/containers/${id}/skills/preview`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ templateId, reload: true }) }))); }
        catch (err) { setError(err); } finally { setBusy(false); }
      }}><Icon name="upload" size={14} />{busy ? '处理中…' : '注入并重载'}</button>
    </div>
    </div>
    {uncertain ? <div role="status" className="application-feedback"><StatusBadge value="unknown" /><span className="resource-meta">请刷新核对后再操作</span></div> : null}
    <ErrorBanner error={error ?? state.error ?? templates.error} />
    {state.data?.initial && state.data.initial.status !== 'completed' ? <div className="application-feedback"><span className="resource-meta">首次注入</span><StatusBadge value={state.data.initial.status} /></div> : null}
    {operation ? <details className="skill-results" open={operation.status !== 'completed'}>
      <summary>最近注入 <StatusBadge value={operation.status} /></summary>
      <div className="skill-results-body stack">
        {operation.reason ? <p className="muted">{operation.reason}</p> : null}
        <div className="table-scroll"><table className="table"><thead><tr><th>Skill 目录</th><th>操作</th><th>文件写入</th><th>详情</th></tr></thead><tbody>{operation.items.map((item) => <tr key={item.directory}><td><code>{item.directory}</code></td><td><span className={item.action === 'remove' ? 'badge badge-error' : 'badge'}>{label(item.action)}</span></td><td><StatusBadge value={item.status} /></td><td>{item.reason || '—'}</td></tr>)}</tbody></table></div>
        {operation.reload ? <div className="stack"><h4>会话重载回执</h4><NativeResults value={operation.native} /></div> : null}
      </div>
    </details> : null}
    {state.data?.directories.length ? <details className="skill-results"><summary>管理范围 <span className="badge">{state.data.directories.length} 个目录</span></summary><div className="skill-results-body"><div className="skill-members">{state.data.directories.map((directory) => <code className="badge" key={directory}>{directory}</code>)}</div></div></details> : null}

    {preview ? <Dialog title="确认注入" onDismiss={() => setPreview(null)} dismissDisabled={busy}><div className="stack">
      <p>将写入所选 Skill；已有同名目录时会整体替换，包括本地修改。下列未选中的平台受管目录将被移除。</p>
      <div className="skill-change-grid"><div><h4>写入/覆盖 · {preview.replace.length}</h4><ul>{preview.replace.map((directory) => <li key={directory}><code>{directory}</code></li>)}</ul></div><div><h4>移除 · {preview.remove.length}</h4><ul>{preview.remove.map((directory) => <li key={directory}><code>{directory}</code></li>)}</ul></div></div>
      {preview.reload ? <p>同时重载相关 Agent 的全部未归档主会话，会中断当前任务。</p> : null}
      <div className="skill-actions"><button className="btn" disabled={busy} onClick={() => setPreview(null)}>取消</button><button className="btn btn-danger" disabled={busy} onClick={async () => {
        setBusy(true); setError(null); setUncertain(false);
        try { await readJson(await authedFetch(`/v1/containers/${id}/skills`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ templateId, reload: preview.reload, confirmation: preview.confirmation }) })); setPreview(null); await state.refetch(); }
        catch (err) { setError(err); setUncertain(!(err instanceof ApiError && err.status >= 400 && err.status < 500)); setPreview(null); await state.refetch(); }
        finally { setBusy(false); }
      }}>确认注入并重载</button></div>
    </div></Dialog> : null}

  </section>;
}

export function NativeResults({ value }: { value: unknown }) {
  if (!isRecord(value)) return <p className="muted">未取得回执</p>;
  if (value.incomplete) return <p role="status">回执不完整 · {String(value.reason)}</p>;
  return <>{Object.entries(value).map(([provider, native]) => {
    if (!isRecord(native)) return null;
    const discovery = isRecord(native.discovery) ? native.discovery : null;
    return <div key={provider}><div className="section-head"><h5>{provider}</h5><span className="badge">{label(String(discovery?.status ?? 'unknown'))}</span></div>{discovery?.reason ? <p className="muted">{String(discovery.reason)}</p> : null}<div className="table-scroll"><table className="table"><thead><tr><th>会话</th><th>工作目录</th><th>回执</th><th>详情</th></tr></thead><tbody>{Array.isArray(native.sessions) ? native.sessions.filter(isRecord).map((session) => <tr key={String(session.agentId)}><td>{String(session.agentId)}</td><td>{String(session.cwd)}</td><td>{label(String(session.status))}</td><td>{String(session.reason ?? '—')}</td></tr>) : null}</tbody></table></div></div>;
  })}</>;
}
