import { useEffect, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { ErrorBanner, Field, Icon, SelectMenu } from '../../shared/ui';
import { listSkillTemplates } from './skills-api';
import { useInjectionProgress } from './useInjectionProgress';
import { skillTone } from './SkillIcon';
import { AcceptedResourceTags, ResourcePicker } from './ResourceLibrary'
import './skills.css';

export function SkillsPanel({ id, running, lockedTemplate, onBusyChange, onCancel }: {
  id: string;
  running: boolean;
  lockedTemplate?: Schemas['SkillTemplate'];
  onBusyChange?: (busy: boolean) => void;
  onCancel?: () => void;
}) {
  const templates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates, enabled: !lockedTemplate });
  const client = useQueryClient();
  const inventory = useQuery({ queryKey: ['worker-skill-inventory', id], queryFn: async () => readJson<{ items: string[] }>(await authedFetch(`/v1/containers/${id}/skills/inventory`)), enabled: !lockedTemplate && running });
  const [selectedTemplate, setSelectedTemplate] = useState('');
  const templateId = lockedTemplate?.id ?? selectedTemplate;
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [uncertain, setUncertain] = useState(false);
  const progress = useInjectionProgress(id, 'skills', { busy, failed: error !== null, uncertain, onBusyChange });
  const operationStatus = progress.operation?.status;
  useEffect(() => {
    if (operationStatus && !['accepted', 'dispatched'].includes(operationStatus)) void client.invalidateQueries({ queryKey: ['worker-skill-inventory', id] });
  }, [client, id, operationStatus]);
  return <section className={lockedTemplate ? 'stack' : 'card env-apply'}>
    {!lockedTemplate ? <div className="section-head"><h3>Skill</h3></div> : null}
    {!lockedTemplate ? <Field label="已有 Skill">
      {!running ? <span className="muted">环境运行后可读取</span> : inventory.isPending ? <span className="muted">读取中…</span> : inventory.isSuccess ? <div className="skill-members skill-inventory">{inventory.data.items.map((name) => <span className="badge skill-tag" data-tone={skillTone(name)} key={name}>{name}</span>)}{!inventory.data.items.length ? <span className="muted">暂无 Skill</span> : null}</div> : null}
    </Field> : null}
    {!lockedTemplate ? <AcceptedResourceTags kind="skill" worker={id} /> : null}
    <ErrorBanner error={error ?? (!lockedTemplate ? inventory.error ?? templates.error : null)} />
    <p className="muted">同名 Skill 目录将整体替换，本地修改及额外文件会丢失；其他 Skill 保留。将中断并重载已安装 Codex/OMP 的未归档顶层会话，不自动续跑。</p>
    <div className="assembly-controls">
      {!lockedTemplate ? <div className="form-field"><span>Skill / 组合模板</span><div className="row"><ResourcePicker kind="skill" worker={id} disabled={!running || busy || progress.pending} onApplied={() => { void inventory.refetch(); }} >{(close) => <div className="stack"><p className="muted">选择一个组合模板；共享 Skill 可直接选用完整文件包，不必先复制。</p><ErrorBanner error={templates.error} /><SelectMenu ariaLabel="skill 模板" value={selectedTemplate} disabled={busy || progress.pending} onChange={(value) => { setSelectedTemplate(value); progress.reset(); setError(null); close(); }} placeholder="选择模板" searchable searchPlaceholder="搜索名称或 ID" options={(templates.data?.items ?? []).map((item) => ({ value: item.id, label: item.name, searchText: `${item.name} ${item.id}`, note: `v${item.revision}` }))} /></div>}</ResourcePicker><span className="resource-meta">{templates.data?.items.find((item) => item.id === selectedTemplate)?.name ?? '尚未选择模板'}</span></div></div> : null}
      <div className={lockedTemplate ? 'dialog-actions' : 'skill-actions'}>
      {onCancel ? <button type="button" className="btn" disabled={progress.pending} onClick={onCancel}>取消</button> : null}
      <button type="button" className="btn btn-primary operation-feedback" data-state={progress.feedbackState} aria-live="polite" aria-busy={progress.pending} title={progress.description} disabled={!running || !templateId || progress.pending || uncertain || !!progress.operation} onClick={async () => {
        if (!running || !templateId || busy || uncertain || progress.operation) return;
        setBusy(true); setError(null);
        let submitting = false;
        try {
          const preview = await readJson<Schemas['InjectionConfirmation']>(await authedFetch(`/v1/containers/${id}/skills/preview`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ templateId, reload: true }) }));
          submitting = true;
          const operation = await readJson<Schemas['InjectionOperation']>(await authedFetch(`/v1/containers/${id}/skills`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ templateId, reload: true, confirmation: preview.confirmation }) }));
          progress.start(operation);
        } catch (err) {
          setError(err);
          setUncertain(submitting && !(err instanceof ApiError && err.status >= 400 && err.status < 500));
        } finally { setBusy(false); }
      }}><Icon name="upload" size={14} />{progress.label ?? '注入并重载'}</button>
    </div>
    </div>
  </section>;
}
