import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Info } from '@phosphor-icons/react';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { ErrorBanner, Field, Icon, SelectMenu } from '../../shared/ui';
import { listSkillTemplates } from './skills-api';
import { useAssemblyFeedback } from './AssemblyFeedback';
import { skillTone } from './SkillIcon';
import './skills.css';

export function SkillsPanel({ id, workerName, running, lockedTemplate, onBusyChange, onAccepted, onCancel }: {
  id: string;
  workerName: string;
  running: boolean;
  lockedTemplate?: Schemas['SkillTemplate'];
  onBusyChange?: (busy: boolean) => void;
  onAccepted?: () => void;
  onCancel?: () => void;
}) {
  const templates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates, enabled: !lockedTemplate });
  const feedback = useAssemblyFeedback();
  const inventory = useQuery({ queryKey: ['worker-skill-inventory', id], queryFn: async ({ signal }) => readJson<{ items: string[] }>(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/skills/inventory`, { scope: feedback.scope, signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]) })), enabled: !lockedTemplate && running });
  const [selectedTemplate, setSelectedTemplate] = useState('');
  const templateId = lockedTemplate?.id ?? selectedTemplate;
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [uncertain, setUncertain] = useState(false);
  const processing = feedback.pending(id);
  const blocked = !running || busy || processing || uncertain;
  const path = `/v1/containers/${encodeURIComponent(id)}/skills`;
  const init = { scope: feedback.scope, method: 'POST', headers: { 'Content-Type': 'application/json' } };

  async function apply() {
    if (blocked || !templateId) return;
    const request = { templateId, reload: true };
    setBusy(true); onBusyChange?.(true); setError(null);
    try {
      const { confirmation } = await readJson<Schemas['WorkerSkillsPreview']>(await authedFetch(`${path}/preview`, { ...init, body: JSON.stringify(request) }));
      try {
        const operation = await readJson<Schemas['InjectionOperation']>(await authedFetch(path, { ...init, body: JSON.stringify({ ...request, confirmation }) }));
        feedback.track({ kind: 'skills', workerId: id, workerName, operationId: operation.id });
        onAccepted?.();
      } catch (err) {
        const unconfirmed = !(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408);
        setUncertain(unconfirmed);
        setError(unconfirmed ? '提交结果无法确认，请回读 Skill 清单核实。' : err);
      }
    } catch (err) { setError(err); }
    finally { setBusy(false); onBusyChange?.(false); }
  }
  return <section className={lockedTemplate ? 'stack' : 'card env-apply'}>
    {!lockedTemplate ? <div className="section-head"><h3>Skill</h3></div> : null}
    {(!lockedTemplate || uncertain) && running && inventory.data?.items.length ? <Field label="已有 Skill">
      <div className="skill-members skill-inventory">{inventory.data.items.map((name) => <span className="badge skill-tag" data-tone={skillTone(name)} key={name}>{name}</span>)}</div>
    </Field> : null}
    <ErrorBanner error={error ?? (!lockedTemplate ? inventory.error ?? templates.error : null)} />
    <div className="banner banner-hint"><Info size={16} aria-hidden="true" /><span>同名 Skill 目录将整体替换，本地修改及额外文件会丢失，其他 Skill 保留。注入后会请求重载。</span></div>
    <div className="assembly-controls">
      {!lockedTemplate ? <div className="form-field"><span>模板</span><SelectMenu ariaLabel="skill 模板" value={selectedTemplate} disabled={blocked} onChange={(value) => { setSelectedTemplate(value); setError(null); }} placeholder="选择模板" searchable searchPlaceholder="搜索名称或 ID" options={(templates.data?.items ?? []).map((item) => ({ value: item.id, label: item.name, searchText: `${item.name} ${item.id}`, note: `v${item.revision}` }))} /></div> : null}
      <div className={lockedTemplate ? 'dialog-actions' : 'skill-actions'}>
        {onCancel ? <button type="button" className="btn" disabled={busy} onClick={onCancel}>取消</button> : null}
        <button type="button" className="btn btn-primary" aria-busy={busy} disabled={blocked || !templateId} onClick={() => void apply()}><Icon name="upload" size={14} />{busy ? '正在提交…' : processing ? '后台处理中' : '确认注入'}</button>
      </div>
    </div>
    {uncertain ? <>
      <ErrorBanner error={inventory.error} />
      <button type="button" className="btn btn-small" disabled={inventory.isFetching} onClick={() => void inventory.refetch()}>{inventory.isFetching ? '回读中…' : '回读 Skill 清单'}</button>
      {inventory.isSuccess && !inventory.isFetching && inventory.data.items.length === 0 ? <p className="muted">当前 Skill 清单为空。</p> : null}
    </> : null}
  </section>;
}
