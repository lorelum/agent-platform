import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Info } from '@phosphor-icons/react';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { Dialog, ErrorBanner, Field, Icon, SelectMenu } from '../../shared/ui';
import { listSkillTemplates } from './skills-api';
import { useAssemblyFeedback } from './AssemblyFeedback';
import { AssemblyReload, AssemblyReloadChoice } from './AssemblyReload';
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
  const [reload, setReload] = useState(false);
  const [preview, setPreview] = useState<(Schemas['WorkerSkillsPreview'] & { templateId: string }) | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [uncertain, setUncertain] = useState(false);
  const processing = feedback.pending(id);
  const blocked = !running || busy || processing || uncertain;
  const path = `/v1/containers/${encodeURIComponent(id)}/skills`;
  const init = { scope: feedback.scope, method: 'POST', headers: { 'Content-Type': 'application/json' } };

  async function prepare() {
    if (blocked || !templateId) return;
    setBusy(true); onBusyChange?.(true); setError(null);
    try {
      const prepared = await readJson<Schemas['WorkerSkillsPreview']>(await authedFetch(`${path}/preview`, { ...init, body: JSON.stringify({ templateId, reload }) }));
      setPreview({ ...prepared, templateId });
    } catch (err) { setError(err); }
    finally { setBusy(false); onBusyChange?.(false); }
  }

  async function apply() {
    if (blocked || !preview) return;
    const { templateId, reload, confirmation } = preview;
    setBusy(true); onBusyChange?.(true); setError(null);
    try {
      const operation = await readJson<Schemas['InjectionOperation']>(await authedFetch(path, { ...init, body: JSON.stringify({ templateId, reload, confirmation }) }));
      feedback.track({ kind: 'skills', workerId: id, workerName, operationId: operation.id });
      onAccepted?.();
    } catch (err) {
      const unconfirmed = !(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408);
      setUncertain(unconfirmed);
      setError(unconfirmed ? '提交结果无法确认，请回读 Skill 清单核实。' : err);
    } finally { setPreview(null); setBusy(false); onBusyChange?.(false); }
  }
  return <section className={lockedTemplate ? 'stack' : 'card env-apply'}>
    {!lockedTemplate ? <div className="section-head"><h3>Skill</h3></div> : null}
    {(!lockedTemplate || uncertain) && running && inventory.data?.items.length ? <Field label="已有 Skill">
      <div className="skill-members skill-inventory">{inventory.data.items.map((name) => <span className="badge skill-tag" data-tone={skillTone(name)} key={name}>{name}</span>)}</div>
    </Field> : null}
    <ErrorBanner error={error ?? (!lockedTemplate ? inventory.error ?? templates.error : null)} />
    <div className="banner banner-hint"><Info size={16} aria-hidden="true" /><span>同名 Skill 目录将整体替换，本地修改及额外文件会丢失，其他 Skill 保留。</span></div>
    <div className="assembly-controls">
      {!lockedTemplate ? <div className="form-field"><span>模板</span><SelectMenu ariaLabel="skill 模板" value={selectedTemplate} disabled={blocked || !!preview} onChange={(value) => { setSelectedTemplate(value); setError(null); }} placeholder="选择模板" searchable searchPlaceholder="搜索名称或 ID" options={(templates.data?.items ?? []).map((item) => ({ value: item.id, label: item.name, searchText: `${item.name} ${item.id}`, note: `v${item.revision}` }))} /></div> : null}
      <AssemblyReload reload={reload} disabled={blocked || !!preview} onChange={setReload} />
      <div className={lockedTemplate ? 'dialog-actions' : 'skill-actions'}>
        {onCancel ? <button type="button" className="btn" disabled={busy} onClick={onCancel}>取消</button> : null}
        <button type="button" className="btn btn-primary" aria-busy={busy && !preview} disabled={blocked || !templateId || !!preview} onClick={() => void prepare()}><Icon name="upload" size={14} />{busy && !preview ? '正在生成预览…' : processing ? '后台处理中' : '预览注入'}</button>
      </div>
    </div>
    {uncertain ? <>
      <ErrorBanner error={inventory.error} />
      <button type="button" className="btn btn-small" disabled={inventory.isFetching} onClick={() => void inventory.refetch()}>{inventory.isFetching ? '回读中…' : '回读 Skill 清单'}</button>
      {inventory.isSuccess && !inventory.isFetching && inventory.data.items.length === 0 ? <p className="muted">当前 Skill 清单为空。</p> : null}
    </> : null}
    {preview ? <Dialog title="确认注入 Skill" onDismiss={() => setPreview(null)} dismissDisabled={busy}>
      <div className="stack">
        <Field label="目标环境">{workerName}</Field>
        <p>以下目录有同名项时将整体替换，其他 Skill 保留。</p>
        {preview.replace.length > 0 ? <ul>{preview.replace.map((name) => <li key={name}><code>{name}</code></li>)}</ul> : <p className="muted">没有待写入的 Skill 目录。</p>}
        <AssemblyReloadChoice reload={preview.reload} />
        <div className="dialog-actions">
          <button type="button" className="btn" disabled={busy} onClick={() => setPreview(null)}>取消</button>
          <button type="button" className="btn btn-primary" disabled={blocked} onClick={() => void apply()}>{busy ? '提交中…' : '确认注入'}</button>
        </div>
      </div>
    </Dialog> : null}
  </section>;
}
