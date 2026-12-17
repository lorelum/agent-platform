import { useEffect, useRef, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Agent, Schemas } from '@/api/client';
import { ApiError, authedFetch, readJson } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { listResidentAgents } from '@/features/runtime-assets/api';
import { listInstructions } from './api';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { SectionCard } from '@/components/Layout';
import { SelectMenu } from '@/components/SelectMenu';
import { assemblyReloadSummary } from '@/features/resources/AssemblyReload';
import { useOptionalAssemblyFeedback } from '@/app/AssemblyFeedback';
import { useInjectionProgress } from '@/features/resources/useInjectionProgress';

export function InstructionsPanel({
  id,
  workerName,
  running,
  agents,
  lockedInstruction,
  onBusyChange,
  onAccepted,
  onCancel,
}: {
  id: string;
  workerName?: string;
  running: boolean;
  agents: string[];
  lockedInstruction?: Schemas['Instruction'];
  onBusyChange?: (busy: boolean) => void;
  onAccepted?: () => void;
  onCancel?: () => void;
}) {
  const profiles = useQuery({ queryKey: ['instructions'], queryFn: listInstructions, enabled: !lockedInstruction });
  const residentAgentsQuery = useQuery({
    queryKey: queryKeys.runtimeAssets.residentAgents(),
    queryFn: listResidentAgents,
    staleTime: Infinity,
  });
  const supportedInstructionAgents = (residentAgentsQuery.data ?? [])
    .filter((item) => item.capabilities.instructions)
    .map((item) => item.id);
  const installedInstructionAgents = supportedInstructionAgents.filter((agent) => agents.includes(agent));
  const toast = useToast();
  const feedback = useOptionalAssemblyFeedback();
  const useGlobalActivity = Boolean(feedback);
  const [selected, setSelected] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [uncertain, setUncertain] = useState(false);
  const [clearAgent, setClearAgent] = useState<Agent | null>(null);
  const [activeAgent, setActiveAgent] = useState<Agent | null>(null);
  const reportedKeyRef = useRef<string | null>(null);
  const localOpIdRef = useRef<string>('');
  const progress = useInjectionProgress(id, { busy, uncertain, onBusyChange });
  const path = `/v1/containers/${encodeURIComponent(id)}/instructions`;
  const trackingGlobally = Boolean(useGlobalActivity && feedback?.pending(id, 'instructions'));
  const current = useQuery({
    queryKey: ['worker-instructions', id],
    queryFn: async ({ signal }) =>
      readJson<Schemas['WorkerInstructions']>(
        await authedFetch(path, { signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]) }),
      ),
    enabled: !lockedInstruction && !progress.tracking,
    refetchInterval: (query) =>
      !trackingGlobally &&
      !query.state.error &&
      query.state.data?.items.some((item) => ['accepted', 'dispatched'].includes(item.status))
        ? 1000
        : false,
  });
  const blocked =
    !running ||
    busy ||
    trackingGlobally ||
    progress.pending ||
    progress.state === 'unknown' ||
    (!lockedInstruction && current.data?.items.some((item) => ['accepted', 'dispatched'].includes(item.status)));

  async function apply(agent: Agent, configId?: string) {
    if (blocked) return;
    const request = { agent, configId, clear: configId === undefined, reload: true };
    const init = { method: 'POST', headers: { 'Content-Type': 'application/json' } };
    setBusy(true);
    setError(null);
    progress.reset();
    try {
      const { confirmation } = await readJson<Schemas['InstructionConfirmation']>(
        await authedFetch(`${path}/preview`, { ...init, body: JSON.stringify(request) }),
      );
      setClearAgent(request.clear ? agent : null);
      setActiveAgent(agent);
      reportedKeyRef.current = null;
      localOpIdRef.current = `local-ins-${Date.now()}`;
      try {
        const operation = await readJson<Schemas['InjectionOperation']>(
          await authedFetch(path, { ...init, body: JSON.stringify({ ...request, confirmation }) }),
        );
        if (operation.id) localOpIdRef.current = operation.id;
        const agentTitle = agent === 'omp' ? 'OMP' : 'Codex';
        const actionLabel = request.clear ? `清除 ${agentTitle} 用户指令` : `${agentTitle} 用户指令`;
        if (
          useGlobalActivity &&
          feedback &&
          operation.id &&
          (['accepted', 'dispatched'].includes(operation.status) || operation.status === 'unknown')
        ) {
          feedback.track({
            kind: 'instructions',
            workerId: id,
            workerName,
            operationId: operation.id,
            label: actionLabel,
          });
          if (['accepted', 'dispatched'].includes(operation.status)) onAccepted?.();
          if (!lockedInstruction) void current.refetch();
        } else {
          progress.start(operation);
          if (!['accepted', 'dispatched'].includes(operation.status) && !lockedInstruction) void current.refetch();
        }
      } catch (err) {
        if (!useGlobalActivity) setError(err);
        const isUncertain = !(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408);
        setUncertain(isUncertain);
        if (useGlobalActivity && feedback) {
          const status = isUncertain ? 'unknown' : 'failed';
          reportedKeyRef.current = `${localOpIdRef.current}:${status}`;
          const agentTitle = agent === 'omp' ? 'OMP' : 'Codex';
          feedback.report({
            kind: 'instructions',
            workerId: id,
            workerName,
            operationId: localOpIdRef.current,
            label: request.clear ? `清除 ${agentTitle} 用户指令` : `${agentTitle} 用户指令`,
            outcome: {
              status,
              reason: err instanceof Error ? err.message : isUncertain ? '结果未知，请回读核实。' : '用户指令操作失败。',
            },
          });
        }
      }
    } catch (err) {
      if (!useGlobalActivity) setError(err);
      if (useGlobalActivity && feedback) {
        const agentTitle = agent === 'omp' ? 'OMP' : 'Codex';
        feedback.report({
          kind: 'instructions',
          workerId: id,
          workerName,
          operationId: `local-ins-err-${Date.now()}`,
          label: request.clear ? `清除 ${agentTitle} 用户指令` : `${agentTitle} 用户指令`,
          outcome: {
            status: 'failed',
            reason: err instanceof Error ? err.message : '用户指令预检失败。',
          },
        });
      }
    } finally {
      setBusy(false);
    }
  }

  useEffect(() => {
    if (!progress.operation && progress.state !== 'unknown') return;
    if (useGlobalActivity && !progress.operation) return;
    const opId = progress.operation?.id || localOpIdRef.current || `local-ins-${Date.now()}`;
    const agentTag = (clearAgent ?? activeAgent) === 'omp' ? 'OMP' : (clearAgent ?? activeAgent) === 'codex' ? 'Codex' : '';
    const actionLabel = clearAgent
      ? `清除 ${agentTag} 用户指令`
      : agentTag
        ? `${agentTag} 用户指令`
        : '用户指令';

    if (useGlobalActivity && feedback) {
      if (progress.pending) return;
      const status =
        progress.operation?.status === 'partial'
          ? 'partial'
          : progress.fileStatus === 'succeeded'
            ? 'succeeded'
            : progress.fileStatus === 'failed' || progress.operation?.status === 'failed'
              ? 'failed'
              : 'unknown';
      const doneKey = `${opId}:${status}:${progress.operation?.reason ?? ''}`;
      if (reportedKeyRef.current === doneKey) return;
      reportedKeyRef.current = doneKey;
      const reloadNote =
        progress.reloadRequested && status !== 'failed' ? assemblyReloadSummary(progress.reloadStatus) : '';
      const reason =
        progress.operation?.reason ||
        (status === 'succeeded'
          ? reloadNote || (clearAgent ? `已移除 ${agentTag} 用户指令文件。` : `已写入 ${agentTag} AGENTS.md。`)
          : status === 'failed'
            ? '用户指令操作失败。'
            : progress.description || '结果未知，请回读核实后再操作。');
      feedback.report({
        kind: 'instructions',
        workerId: id,
        workerName,
        operationId: opId,
        label: actionLabel,
        outcome: {
          status,
          reason,
          operation: progress.operation && 'reload' in progress.operation ? progress.operation : undefined,
        },
      });
      return;
    }

    if (progress.pending || !progress.operation || progress.fileStatus !== 'succeeded') return;
    const key = progress.operation.id ?? `${clearAgent ?? 'apply'}-succeeded`;
    if (reportedKeyRef.current === key) return;
    reportedKeyRef.current = key;
    toast.success(clearAgent ? `已清除 ${clearAgent === 'omp' ? 'OMP' : 'Codex'} 用户指令` : '用户指令已注入');
  }, [
    activeAgent,
    clearAgent,
    current,
    feedback,
    id,
    progress,
    toast,
    useGlobalActivity,
    workerName,
  ]);

  const available = (lockedInstruction ? [lockedInstruction] : (profiles.data?.items ?? [])).filter((p) =>
    installedInstructionAgents.includes(p.agent),
  );
  const choice = available.find((p) => p.id === (lockedInstruction?.id ?? selected));
  const configured = current.data?.items.filter((item) => agents.includes(item.agent) && item.instruction) ?? [];

  const content = (
    <div className="stack">
      {(!lockedInstruction || uncertain) && configured.length ? (
        <div className="instruction-status-list">
          {configured.map((item) =>
            item.instruction ? (
              <div className="instruction-status-row" key={item.agent}>
                <div className="instruction-status-main">
                  <span className="instruction-status-label">
                    {item.agent === 'omp' ? 'OMP' : 'Codex'} · AGENTS.md
                  </span>
                  <span className="instruction-status-name" title={item.instruction.name}>
                    {item.instruction.name}
                  </span>
                </div>
                <span
                  className={`badge badge-${
                    item.instruction.status === 'succeeded'
                      ? 'ok'
                      : item.instruction.status === 'failed'
                        ? 'error'
                        : 'warn'
                  }`}
                >
                  <span className="badge-dot" aria-hidden="true" />
                  {item.instruction.status === 'succeeded'
                    ? '文件已写入'
                    : item.instruction.status === 'failed'
                      ? '文件操作失败'
                      : item.instruction.status === 'accepted' || item.instruction.status === 'dispatched'
                        ? '文件处理中'
                        : '文件结果未知'}
                </span>
              </div>
            ) : null,
          )}
        </div>
      ) : null}

      <ErrorBanner error={error ?? residentAgentsQuery.error ?? (uncertain || !lockedInstruction ? (current.error ?? profiles.error) : null)} />

      {lockedInstruction ? (
        <div className="dialog-actions">
          {onCancel ? (
            <button type="button" className="btn" disabled={busy} onClick={onCancel}>
              {progress.operation || uncertain ? '关闭' : '取消'}
            </button>
          ) : null}
          <button
            type="button"
            className="btn btn-primary"
            aria-busy={busy}
            disabled={blocked || !choice}
            onClick={() => {
              if (choice) void apply(choice.agent, choice.id);
            }}
          >
            <Icon name="upload" size={14} />
            注入
          </button>
        </div>
      ) : (
        <div className="row" style={{ alignItems: 'flex-end' }}>
          <div style={{ flex: 1, minWidth: 200 }}>
            <FormField label="目标配置">
              <SelectMenu
                ariaLabel="用户指令配置"
                value={selected}
                disabled={blocked}
                onChange={(value) => {
                  setSelected(value);
                  setError(null);
                }}
                placeholder="选择命名配置"
                searchable
                searchPlaceholder="搜索名称或 ID"
                options={available.map((p) => ({
                  value: p.id,
                  label: `${p.name} · ${p.agent === 'omp' ? 'OMP' : 'Codex'}`,
                  searchText: `${p.name} ${p.id} ${p.agent}`,
                  note: `v${p.revision}`,
                }))}
              />
            </FormField>
          </div>
          <div className="row skill-actions">
            {onCancel ? (
              <button type="button" className="btn" disabled={busy} onClick={onCancel}>
                {progress.operation || uncertain ? '关闭' : '取消'}
              </button>
            ) : null}
            <button
              type="button"
              className="btn btn-primary"
              aria-busy={busy}
              disabled={blocked || !choice}
              onClick={() => {
                if (choice) void apply(choice.agent, choice.id);
              }}
            >
              <Icon name="upload" size={14} />
              注入
            </button>
          </div>
        </div>
      )}

      {!lockedInstruction ? (
        <div
          className="row skill-actions"
          style={{ paddingTop: 'var(--space-3)', borderTop: '1px solid var(--border-subtle)' }}
        >
          {installedInstructionAgents.map((agent) => (
            <ActionButton
              key={agent}
              icon="trash"
              label={`清除 ${agent}`}
              busyLabel="清除中…"
              disabled={blocked}
              onClick={() => void apply(agent)}
            />
          ))}
        </div>
      ) : null}

      {!useGlobalActivity && (progress.pending || progress.operation || progress.state === 'unknown') ? (
        <div className="card-subtle row small" role="status">
          {progress.pending ? (
            <span className="badge badge-info">
              <Icon name="spinner" size={12} className="spin" />
              {busy ? '正在提交…' : '处理中…'}
            </span>
          ) : (
            <>
              <span
                className={`badge badge-${
                  progress.fileStatus === 'succeeded'
                    ? 'ok'
                    : progress.fileStatus === 'failed'
                      ? 'error'
                      : 'warn'
                }`}
              >
                <span className="badge-dot" aria-hidden="true" />
                {progress.fileStatus === 'succeeded'
                  ? clearAgent
                    ? '已清除'
                    : '已写入'
                  : progress.fileStatus === 'failed'
                    ? '操作失败'
                    : '结果未知'}
              </span>
              {progress.reloadRequested && progress.fileStatus !== 'failed' ? (
                <span className="muted">{assemblyReloadSummary(progress.reloadStatus)}</span>
              ) : null}
              {progress.operation?.reason ? <span className="muted">{progress.operation.reason}</span> : null}
              {progress.description ? <span className="muted">{progress.description}</span> : null}
            </>
          )}
        </div>
      ) : null}

      {(!useGlobalActivity && progress.state === 'unknown') || (useGlobalActivity && uncertain) ? (
        <div>
          <button
            type="button"
            className="btn btn-small"
            disabled={current.isFetching}
            onClick={async () => {
              if (!uncertain && progress.readBack()) return;
              const result = await current.refetch();
              if (!result.isError) {
                setUncertain(false);
                setError(null);
              }
            }}
          >
            {current.isFetching ? '回读中…' : '回读文件与操作状态'}
          </button>
        </div>
      ) : null}
    </div>
  );

  return lockedInstruction ? (
    <section className="stack">{content}</section>
  ) : (
    <SectionCard title="用户指令">{content}</SectionCard>
  );
}

export function InitialInstructions({
  agents,
  value,
  onChange,
  disabled,
}: {
  agents: string[];
  value: Partial<Record<string, string>>;
  onChange: (agent: string, id: string) => void;
  disabled: boolean;
}) {
  const profiles = useQuery({ queryKey: ['instructions'], queryFn: listInstructions });
  return (
    <FormField label="首次用户指令">
      <div className="kv-grid">
        {agents.map((agent) => {
          const entries = profiles.data?.items.filter((profile) => profile.agent === agent) ?? [];
          const currentId = value[agent] ?? '';
          const label = agent === 'codex' ? 'Codex' : 'OMP';
          return (
            <FormField label={<span className="muted small">{label}</span>} key={agent}>
              <SelectMenu
                ariaLabel={`${label} 首次用户指令`}
                value={currentId}
                disabled={disabled || profiles.isPending || profiles.isError}
                options={[{ value: '', label: '不注入' }, ...entries.map((profile) => ({ value: profile.id, label: profile.name }))]}
                onChange={(id) => onChange(agent, id)}
              />
            </FormField>
          );
        })}
      </div>
      <ErrorBanner error={profiles.error} />
    </FormField>
  );
}
