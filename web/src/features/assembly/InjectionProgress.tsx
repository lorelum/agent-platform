import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';

type Operation = Schemas['InjectionOperation'];
export function useInjectionProgress(id: string, kind: 'skills' | 'instructions') {
  const [ticket, setTicket] = useState<(Operation & { startedAt: number }) | null>(null);
  const operationId = ticket?.id ?? '';
  const result = useQuery({
    queryKey: ['injection', kind, id, operationId],
    enabled: !!ticket,
    retry: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    queryFn: async (): Promise<Operation> => {
      if (Date.now() - (ticket?.startedAt ?? 0) > 300_000) return { id: operationId, status: 'unknown', reason: '等待结果超时' };
      const state = await readJson<Schemas['WorkerSkills'] | { items: Operation[] }>(await authedFetch(`/v1/containers/${id}/${kind}`, { signal: AbortSignal.timeout(10_000) }));
      const operation = 'items' in state ? state.items.find((item) => item.id === operationId) : state.operation;
      return operation?.id === operationId ? operation : { id: operationId, status: 'unknown', reason: '本次操作结果不可确认' };
    },
    refetchInterval: (query) => !query.state.error && (!query.state.data || ['accepted', 'dispatched'].includes(query.state.data.status)) ? 1000 : false,
  });
  const operation: Operation | null = result.isError ? { id: operationId, status: 'unknown', reason: '状态查询失败，请核实后再操作' } : result.data ?? ticket;
  return {
    operation,
    start: (value: Operation) => setTicket({ ...value, startedAt: Date.now() }),
    reset: () => setTicket(null),
  };
}

export function InjectionProgress({ operation, busy, failed, uncertain, label = '注入' }: { operation: Operation | null; busy: boolean; failed: boolean; uncertain: boolean; label?: string }) {
  const status = uncertain ? 'unknown' : busy ? 'accepted' : operation?.status ?? (failed ? 'failed' : null);
  if (!status) return null;
  const text = status === 'accepted' || status === 'dispatched' ? `${label}中…`
    : status === 'completed' ? `${label}成功`
      : status === 'unknown' ? '结果未知，请核实后再操作；不会自动重试。'
        : status === 'partial' ? `${label}失败：部分文件或重载未完成。` : `${label}失败`;
  return <p role="status" className="muted">{text}{operation?.reason ? ` · ${operation.reason}` : ''}</p>;
}
