import { useEffect, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { authedFetch, readJson } from '@/api/client';

type Operation = Schemas['InjectionOperation'];
type OperationKind = 'instructions' | 'mcp';
type Receipt = { id?: string; status: string; reason?: string };
export function useOperationStatus<T extends Receipt>(id: string, kind: OperationKind | null, ticket: T | null, startedAt: number) {
  const client = useQueryClient();
  const operationId = ticket?.id ?? '';
  const pending = ticket?.status === 'accepted' || ticket?.status === 'dispatched';
  const result = useQuery({
    queryKey: ['injection', kind, id, operationId, startedAt],
    enabled: !!kind && pending && !!operationId,
    retry: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    queryFn: async ({ signal }) => {
      if (Date.now() - startedAt > 300_000) return { id: operationId, status: 'unknown' as const, reason: '等待结果超时' };
      const state = await readJson<{ operation?: T; items?: T[] }>(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/${kind}`, { signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]) }));
      client.setQueryData([`worker-${kind}`, id], state);
      const operation = kind === 'instructions' ? state.items?.find((item) => item.id === operationId) : state.operation;
      return operation?.id === operationId ? operation : { id: operationId, status: 'unknown' as const, reason: '本次操作结果不可确认' };
    },
    refetchInterval: (query) => !query.state.error && (!query.state.data || ['accepted', 'dispatched'].includes(query.state.data.status)) ? 1000 : false,
    refetchIntervalInBackground: true,
  });
  if (!kind || !pending) return ticket;
  if (!operationId || result.isError) return { id: operationId, status: 'unknown' as const, reason: '状态查询失败，请核实后再操作' };
  return result.data ?? ticket;
}

export function useInjectionProgress(id: string, { busy, uncertain, onBusyChange }: { busy: boolean; uncertain: boolean; onBusyChange?: (busy: boolean) => void }) {
  const [ticket, setTicket] = useState<(Operation & { startedAt: number }) | null>(null);
  const operation = useOperationStatus(id, 'instructions', ticket, ticket?.startedAt ?? 0);
  const state = uncertain ? 'unknown' : busy || operation?.status === 'accepted' || operation?.status === 'dispatched' ? 'checking'
    : operation?.status ?? 'idle';
  const pending = state === 'checking';
  useEffect(() => { onBusyChange?.(busy); }, [onBusyChange, busy]);
  return {
    tracking: operation?.status === 'accepted' || operation?.status === 'dispatched',
    operation,
    state,
    pending,
    fileStatus: operation && 'file' in operation ? operation.file : undefined,
    reloadStatus: operation && 'reloadStatus' in operation ? operation.reloadStatus : undefined,
    reloadRequested: ticket?.reload,
    description: state === 'unknown' ? '结果未知。请回读核实，再决定是否重新应用。' : undefined,
    start: (value: Operation) => setTicket({ ...value, startedAt: Date.now() }),
    reset: () => setTicket(null),
    canReadBack: Boolean(ticket && (ticket.status === 'accepted' || ticket.status === 'dispatched')),
    readBack: () => {
      if (ticket && (ticket.status === 'accepted' || ticket.status === 'dispatched')) {
        setTicket({ ...ticket, startedAt: Date.now() });
        return true;
      }
      return false;
    },
  };
}

