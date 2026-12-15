import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { ApiError, authedFetch, readJson } from '@/api/client';
import { ErrorBanner } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Field, SectionCard } from '@/components/Layout';
import { SelectMenu } from '@/components/SelectMenu';
import { listSkillTemplates } from './api';
import { useAssemblyFeedback } from '@/app/AssemblyFeedback';
import { skillTagStyle } from './SkillIcon';

export function SkillsPanel({
  id,
  workerName,
  running,
  lockedTemplate,
  onBusyChange,
  onAccepted,
  onCancel,
}: {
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
  const inventory = useQuery({
    queryKey: ['worker-skill-inventory', id],
    queryFn: async ({ signal }) =>
      readJson<Schemas['WorkerSkillInventory']>(
        await authedFetch(`/v1/containers/${encodeURIComponent(id)}/skills/inventory`, {
          scope: feedback.scope,
          signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]),
        }),
      ),
    enabled: !lockedTemplate && running,
  });
  const [selectedTemplate, setSelectedTemplate] = useState('');
  const templateId = lockedTemplate?.id ?? selectedTemplate;
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [uncertain, setUncertain] = useState(false);
  const processing = feedback.pending(id, 'skills');
  const blocked = !running || busy || processing || uncertain;
  const path = `/v1/containers/${encodeURIComponent(id)}/skills`;
  const init = { scope: feedback.scope, method: 'POST', headers: { 'Content-Type': 'application/json' } };

  async function apply() {
    if (blocked || !templateId) return;
    const request = { templateId, reload: true };
    setBusy(true);
    onBusyChange?.(true);
    setError(null);
    try {
      const { confirmation } = await readJson<Schemas['WorkerSkillsPreview']>(
        await authedFetch(`${path}/preview`, { ...init, body: JSON.stringify(request) }),
      );
      try {
        const operation = await readJson<Schemas['InjectionOperation']>(
          await authedFetch(path, { ...init, body: JSON.stringify({ ...request, confirmation }) }),
        );
        feedback.track({ kind: 'skills', workerId: id, workerName, operationId: operation.id });
        onAccepted?.();
      } catch (err) {
        const unconfirmed = !(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408);
        setUncertain(unconfirmed);
        setError(unconfirmed ? '提交结果无法确认，请回读 Skill 清单核实。' : err);
      }
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
      onBusyChange?.(false);
    }
  }

  const content = (
    <div className="stack">
      {(!lockedTemplate || uncertain) && running && inventory.data?.items.length ? (
        <Field label="已有 Skill">
          <div className="row scroll-box" style={{ gap: 6, maxHeight: 132 }}>
            {inventory.data.items.map((name) => (
              <span className="chip" style={skillTagStyle(name)} key={name}>
                {name}
              </span>
            ))}
          </div>
        </Field>
      ) : null}
      <ErrorBanner error={error ?? (!lockedTemplate ? (inventory.error ?? templates.error) : null)} />
      {lockedTemplate ? (
        <div className="dialog-actions">
          {onCancel ? (
            <button type="button" className="btn" disabled={busy} onClick={onCancel}>
              取消
            </button>
          ) : null}
          <button
            type="button"
            className="btn btn-primary"
            aria-busy={busy}
            disabled={blocked || !templateId}
            onClick={() => void apply()}
          >
            <Icon name="upload" size={14} />
            {busy ? '正在提交…' : processing ? '后台处理中' : '注入'}
          </button>
        </div>
      ) : (
        <div className="row" style={{ alignItems: 'flex-end' }}>
          <div style={{ flex: 1, minWidth: 200 }}>
            <FormField label="模板">
              <SelectMenu
                ariaLabel="skill 模板"
                value={selectedTemplate}
                disabled={blocked}
                onChange={(value) => {
                  setSelectedTemplate(value);
                  setError(null);
                }}
                placeholder="选择模板"
                searchable
                searchPlaceholder="搜索名称或 ID"
                options={(templates.data?.items ?? []).map((item) => ({
                  value: item.id,
                  label: item.name,
                  searchText: `${item.name} ${item.id}`,
                  note: `v${item.revision}`,
                }))}
              />
            </FormField>
          </div>
          <div className="row skill-actions">
            {onCancel ? (
              <button type="button" className="btn" disabled={busy} onClick={onCancel}>
                取消
              </button>
            ) : null}
            <button
              type="button"
              className="btn btn-primary"
              aria-busy={busy}
              disabled={blocked || !templateId}
              onClick={() => void apply()}
            >
              <Icon name="upload" size={14} />
              {busy ? '正在提交…' : processing ? '后台处理中' : '注入'}
            </button>
          </div>
        </div>
      )}
      {uncertain ? (
        <div className="stack-sm">
          <ErrorBanner error={inventory.error} />
          <div>
            <button
              type="button"
              className="btn btn-small"
              disabled={inventory.isFetching}
              onClick={async () => {
                const result = await inventory.refetch();
                if (!result.isError) {
                  setUncertain(false);
                  setError(null);
                }
              }}
            >
              {inventory.isFetching ? '回读中…' : '回读 Skill 清单'}
            </button>
          </div>
          {inventory.isSuccess && !inventory.isFetching && inventory.data.items.length === 0 ? (
            <p className="muted small">当前 Skill 清单为空。</p>
          ) : null}
        </div>
      ) : null}
    </div>
  );

  return lockedTemplate ? <section className="stack">{content}</section> : <SectionCard title="Skill">{content}</SectionCard>;
}
