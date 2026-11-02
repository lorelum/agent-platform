import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { ErrorBanner, SelectMenu } from '../../shared/ui';
import { listSkillTemplates } from './skills-api';
import { InjectionProgress, useInjectionProgress } from './InjectionProgress';
import './skills.css';

export function SkillsPanel({ id, running, lockedTemplate, onBusyChange, onCancel }: {
  id: string;
  running: boolean;
  lockedTemplate?: Schemas['SkillTemplate'];
  onBusyChange?: (busy: boolean) => void;
  onCancel?: () => void;
}) {
  const templates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates, enabled: !lockedTemplate });
  const [selectedTemplate, setSelectedTemplate] = useState('');
  const templateId = lockedTemplate?.id ?? selectedTemplate;
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [uncertain, setUncertain] = useState(false);
  const progress = useInjectionProgress(id, 'skills');
  return <section className={lockedTemplate ? 'stack' : 'card stack'}>
    {!lockedTemplate ? <h3>Skill</h3> : null}
    {!lockedTemplate ? <div className="form-field"><span>模板</span><SelectMenu ariaLabel="skill 模板" value={selectedTemplate} disabled={busy || ['accepted', 'dispatched'].includes(progress.operation?.status ?? '')} onChange={(value) => { setSelectedTemplate(value); progress.reset(); setError(null); }} placeholder="选择模板" searchable searchPlaceholder="搜索名称或 ID" options={(templates.data?.items ?? []).map((item) => ({ value: item.id, label: item.name, searchText: `${item.name} ${item.id}`, note: `v${item.revision}` }))} /></div> : null}
    <p className="muted">同名 Skill 整目录覆盖，不同名保留；重载会中断当前相关会话。</p>
    <ErrorBanner error={error ?? (!lockedTemplate ? templates.error : null)} />
    <InjectionProgress operation={progress.operation} busy={busy} failed={error !== null} uncertain={uncertain} />
    <div className={lockedTemplate ? 'dialog-actions' : 'row'}>
      {onCancel ? <button type="button" className="btn" disabled={busy} onClick={onCancel}>取消</button> : null}
      <button type="button" className="btn btn-primary" disabled={!running || !templateId || busy || uncertain || !!progress.operation} onClick={async () => {
        if (!running || !templateId || busy || uncertain || progress.operation) return;
        setBusy(true); onBusyChange?.(true); setError(null);
        let submitting = false;
        try {
          const preview = await readJson<Schemas['InjectionConfirmation']>(await authedFetch(`/v1/containers/${id}/skills/preview`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ templateId, reload: true }) }));
          submitting = true;
          const operation = await readJson<Schemas['InjectionOperation']>(await authedFetch(`/v1/containers/${id}/skills`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ templateId, reload: true, confirmation: preview.confirmation }) }));
          progress.start(operation);
        } catch (err) {
          setError(err);
          setUncertain(submitting && !(err instanceof ApiError && err.status >= 400 && err.status < 500));
        } finally { setBusy(false); onBusyChange?.(false); }
      }}>{busy ? '注入中…' : '注入并重载'}</button>
    </div>
  </section>;
}
