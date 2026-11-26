import { createContext, use, useCallback, useEffect, useState, type ReactNode } from 'react';
import { type QueryClient, useQuery } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import { ApiError, authedFetch, readJson, type AuthenticatedRequest, type Schemas } from '../../api/client';
import { Icon } from '../../shared/ui';
import { getContainerOmpConfigStatus } from './agentconfig/api';
import { getCatalogActivationStatus } from './catalog/api';

const labels = { skills: 'Skill 模板', catalog: 'Codex 模型目录', omp: 'OMP 配置' };
type AssemblyKind = keyof typeof labels;
type Ticket = { kind: AssemblyKind; workerId: string; workerName: string; operationId: string };
type Scope = NonNullable<AuthenticatedRequest['scope']>;
type Tracked = Ticket & { scope: Scope; startedAt: number };
type Problem = { status: 'failed' | 'partial' | 'unknown'; reason?: string };
type Result = { status: 'pending' } | { status: 'succeeded' } | Problem;
type Entry = Tracked & { problem?: Problem };

const Feedback = createContext<{
  scope: Scope;
  track: (ticket: Ticket) => void;
  pending: (workerId: string, kind?: AssemblyKind) => boolean;
} | null>(null);

export function useAssemblyFeedback() {
  const value = use(Feedback);
  if (!value) throw new Error('Assembly feedback requires the signed-in shell');
  return value;
}

export function AssemblyFeedback({ scope, pageClient, children }: { scope: Scope; pageClient: QueryClient; children: ReactNode }) {
  const [entries, setEntries] = useState<Entry[]>([]);
  const finish = useCallback((ticket: Tracked, problem?: Problem) => {
    setEntries((items) => items.flatMap((item) => item.operationId === ticket.operationId
      ? problem ? [{ ...item, problem }] : []
      : [item]));
    if (scope !== ticket.scope) return;
    const { kind, workerId } = ticket;
    if (kind === 'skills') {
      void pageClient.invalidateQueries({ queryKey: ['worker-skill-inventory', workerId] });
    } else {
      void pageClient.invalidateQueries({ queryKey: [kind === 'catalog' ? 'catalog-activation' : 'omp-apply', workerId], refetchType: 'none' });
      void pageClient.invalidateQueries({ queryKey: ['environment', workerId] });
    }
  }, [pageClient, scope]);

  function track(ticket: Ticket) {
    const entry = { ...ticket, scope, startedAt: Date.now() };
    setEntries((items) => [...items.filter((item) => !(item.problem && item.workerId === ticket.workerId && item.kind === ticket.kind)), entry]);
  }

  return <Feedback value={{ scope, track, pending: (id, kind) => entries.some((item) => !item.problem && item.workerId === id && (!kind || item.kind === kind)) }}>
    {entries.length > 0 ? <div className="assembly-notices stack" aria-label="装配操作通知">
      {entries.map((item) => {
        const { operationId, workerId, workerName, kind, problem } = item;
        const title = `${workerName} · ${labels[kind]}`;
        if (!problem) return <div className="banner banner-info" role="status" key={operationId}>
          <Watch ticket={item} onFinish={finish} />
          <Icon name="refresh" />
          <span>{title}：已受理，后台处理中。可以继续操作其他环境。</span>
        </div>;
        const outcome = { failed: '应用失败', partial: '部分失败', unknown: '结果无法确认' }[problem.status];
        const search = new URLSearchParams({ tab: kind === 'skills' ? 'resources' : 'agents' });
        if (item.scope === 'management') search.set('scope', 'management');
        return <div className="banner banner-error assembly-notice-error" role="alert" key={operationId}>
          <Icon name="alert" />
          <div>
            <div>{title}：{outcome}。{problem.reason ? ` ${problem.reason}` : ''}</div>
            <Link to={`/environments/${encodeURIComponent(workerId)}?${search}`}>查看环境，核实后再操作</Link>
          </div>
          <button type="button" className="btn btn-ghost btn-small" aria-label={`关闭通知：${title}`} onClick={() => setEntries((items) => items.filter((entry) => entry.operationId !== operationId))}>关闭</button>
        </div>;
      })}
    </div> : null}
    {children}
  </Feedback>;
}

function Watch({ ticket, onFinish }: { ticket: Tracked; onFinish: (ticket: Tracked, problem?: Problem) => void }) {
  const result = useQuery({
    queryKey: ['assembly-feedback', ticket.scope, ticket.workerId, ticket.kind, ticket.operationId],
    queryFn: ({ signal }) => readStatus(ticket, AbortSignal.any([signal, AbortSignal.timeout(10_000)])),
    retry: (count, error) => count === 0 && (!(error instanceof ApiError) || error.status >= 500),
    gcTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    refetchIntervalInBackground: true,
    refetchInterval: ({ state }) => state.data?.status === 'pending' ? (ticket.kind === 'skills' ? 1000 : 2000) : false,
  });
  useEffect(() => {
    if (result.isError) onFinish(ticket, { status: 'unknown', reason: result.error instanceof ApiError && result.error.status === 404 ? '未找到本次操作的结果。' : '状态查询失败。' });
    else if (result.data?.status === 'succeeded') onFinish(ticket);
    else if (result.data && result.data.status !== 'pending') onFinish(ticket, result.data);
  }, [onFinish, result.data, result.error, result.isError, ticket]);
  return null;
}

async function readStatus(ticket: Tracked, signal: AbortSignal): Promise<Result> {
  if (Date.now() - ticket.startedAt >= 300_000) return { status: 'unknown', reason: '等待结果超时。' };
  const { kind, workerId, operationId, scope } = ticket;
  const init = { scope, signal };
  if (kind === 'skills') {
    const { operation } = await readJson<{ operation?: Schemas['InjectionOperation'] }>(await authedFetch(`/v1/containers/${encodeURIComponent(workerId)}/skills`, init));
    if (operation?.id !== operationId) return { status: 'unknown', reason: '未找到本次操作的结果。' };
    if (operation.status === 'accepted' || operation.status === 'dispatched') return { status: 'pending' };
    if (operation.status === 'completed') return { status: 'succeeded' };
    return { status: operation.status, reason: operation.reason };
  }
  const state = kind === 'catalog'
    ? await getCatalogActivationStatus(workerId, operationId, init)
    : await getContainerOmpConfigStatus(workerId, operationId, init);
  if (state.operationId !== operationId || state.status === 'none') return { status: 'unknown', reason: '未找到本次操作的结果。' };
  if (state.status === 'activating' || state.status === 'applying') return { status: 'pending' };
  if (state.status === 'activated') return { status: 'succeeded' };
  const { result } = state;
  const stageReason = result && (result.file.reason || result.discovery.reason ||
    result.directories.find((item) => item.reason)?.reason || result.sessions.find((item) => item.reason)?.reason);
  return { status: state.status, reason: state.failedReason || stageReason };
}
