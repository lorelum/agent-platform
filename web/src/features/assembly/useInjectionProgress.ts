import { useEffect, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';

type Operation = Schemas['InjectionOperation'];
type OperationKind = 'skills' | 'instructions' | 'mcp';
type Receipt = { id?: string; status: string; reason?: string };
export function useOperationStatus<T extends Receipt>(id: string, kind: OperationKind | null, ticket: T | null, startedAt: number) {
  const operationId = ticket?.id ?? '';
  const pending = ticket?.status === 'accepted' || ticket?.status === 'dispatched';
  const result = useQuery({
    queryKey: ['injection', kind, id, operationId],
    enabled: !!kind && pending && !!operationId,
    retry: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    queryFn: async () => {
      if (Date.now() - startedAt > 300_000) return { id: operationId, status: 'unknown' as const, reason: '等待结果超时' };
      const state = await readJson<{ operation?: T; items?: T[] }>(await authedFetch(`/v1/containers/${id}/${kind}`, { signal: AbortSignal.timeout(10_000) }));
      const operation = kind === 'instructions' ? state.items?.find((item) => item.id === operationId) : state.operation;
      return operation?.id === operationId ? operation : { id: operationId, status: 'unknown' as const, reason: '本次操作结果不可确认' };
    },
    refetchInterval: (query) => !query.state.error && (!query.state.data || ['accepted', 'dispatched'].includes(query.state.data.status)) ? 1000 : false,
  });
  if (!kind || !pending) return ticket;
  if (!operationId || result.isError) return { id: operationId, status: 'unknown' as const, reason: '状态查询失败，请核实后再操作' };
  return result.data ?? ticket;
}

export function useInjectionProgress(id: string, kind: 'skills' | 'instructions', { busy, failed, uncertain, onBusyChange }: { busy: boolean; failed: boolean; uncertain: boolean; onBusyChange?: (busy: boolean) => void }) {
  const [ticket, setTicket] = useState<(Operation & { startedAt: number }) | null>(null);
  const operation = useOperationStatus(id, kind, ticket, ticket?.startedAt ?? 0);
  const status = uncertain ? 'unknown' : busy ? 'accepted' : operation?.status ?? (failed ? 'failed' : null);
  const state = status === 'accepted' || status === 'dispatched' ? 'checking'
    : status === 'completed' ? 'succeeded' : status === 'unknown' ? 'unknown' : status ? 'failed' : 'idle';
  const pending = state === 'checking';
  const [feedbackHidden, setFeedbackHidden] = useState(false);
  useEffect(() => {
    setFeedbackHidden(false);
    if (state === 'idle' || state === 'checking') return;
    const timer = window.setTimeout(() => setFeedbackHidden(true), 2000);
    return () => window.clearTimeout(timer);
  }, [state]);
  const feedbackState = feedbackHidden && !pending ? 'idle' : state;
  useEffect(() => { onBusyChange?.(pending); }, [onBusyChange, pending]);
  return {
    operation,
    state,
    feedbackState,
    pending,
    label: feedbackState === 'checking' ? '注入中…' : feedbackState === 'succeeded' ? '注入成功' : feedbackState === 'failed' ? '注入失败' : feedbackState === 'unknown' ? '结果未知' : null,
    description: state === 'unknown' ? `结果未知，请核实后再操作；不会自动重试。${operation?.reason ? ` ${operation.reason}` : ''}` : operation?.reason,
    start: (value: Operation) => setTicket({ ...value, startedAt: Date.now() }),
    reset: () => setTicket(null),
  };
}

