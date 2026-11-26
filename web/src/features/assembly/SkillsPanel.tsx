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
  const inventory = useQuery({ queryKey: ['worker-skill-inventory', id], queryFn: async () => readJson<{ items: string[] }>(await authedFetch(`/v1/containers/${id}/skills/inventory`)), enabled: !lockedTemplate && running });
  const [selectedTemplate, setSelectedTemplate] = useState('');
  const templateId = lockedTemplate?.id ?? selectedTemplate;
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [uncertain, setUncertain] = useState(false);
  const processing = feedback.pending(id);
  return <section className={lockedTemplate ? 'stack' : 'card env-apply'}>
    {!lockedTemplate ? <div className="section-head"><h3>Skill</h3></div> : null}
    {!lockedTemplate && running && inventory.data?.items.length ? <Field label="已有 Skill">
      <div className="skill-members skill-inventory">{inventory.data.items.map((name) => <span className="badge skill-tag" data-tone={skillTone(name)} key={name}>{name}</span>)}</div>
    </Field> : null}
    <ErrorBanner error={error ?? (!lockedTemplate ? inventory.error ?? templates.error : null)} />
    <div className="banner banner-hint"><Info size={16} aria-hidden="true" /><span>同名 Skill 目录将整体替换，本地修改及额外文件会丢失；其他 Skill 保留。将中断并重载已安装 Codex/OMP 的未归档顶层会话，不自动续跑。</span></div>
    <div className="assembly-controls">
      {!lockedTemplate ? <div className="form-field"><span>模板</span><SelectMenu ariaLabel="skill 模板" value={selectedTemplate} disabled={busy || uncertain} onChange={(value) => { setSelectedTemplate(value); setError(null); }} placeholder="选择模板" searchable searchPlaceholder="搜索名称或 ID" options={(templates.data?.items ?? []).map((item) => ({ value: item.id, label: item.name, searchText: `${item.name} ${item.id}`, note: `v${item.revision}` }))} /></div> : null}
      <div className={lockedTemplate ? 'dialog-actions' : 'skill-actions'}>
      {onCancel ? <button type="button" className="btn" disabled={busy} onClick={onCancel}>取消</button> : null}
      <button type="button" className="btn btn-primary" aria-busy={busy} disabled={!running || !templateId || busy || processing || uncertain} onClick={async () => {
        if (!running || !templateId || busy || processing || uncertain) return;
        setBusy(true); onBusyChange?.(true); setError(null);
        let submitting = false;
        try {
          const init = { scope: feedback.scope, method: 'POST', headers: { 'Content-Type': 'application/json' } };
          const path = `/v1/containers/${encodeURIComponent(id)}/skills`;
          const preview = await readJson<Schemas['InjectionConfirmation']>(await authedFetch(`${path}/preview`, { ...init, body: JSON.stringify({ templateId, reload: true }) }));
          submitting = true;
          const operation = await readJson<Schemas['InjectionOperation']>(await authedFetch(path, { ...init, body: JSON.stringify({ templateId, reload: true, confirmation: preview.confirmation }) }));
          feedback.track({ kind: 'skills', workerId: id, workerName, operationId: operation.id });
          onAccepted?.();
        } catch (err) {
          const unconfirmed = submitting && !(err instanceof ApiError && err.status >= 400 && err.status < 500);
          setUncertain(unconfirmed);
          setError(unconfirmed ? '提交结果无法确认，请核实后再操作。' : err);
        } finally { setBusy(false); onBusyChange?.(false); }
      }}><Icon name="upload" size={14} />{busy ? '提交中…' : processing ? '后台处理中' : '注入并重载'}</button>
    </div>
    </div>
  </section>;
}
