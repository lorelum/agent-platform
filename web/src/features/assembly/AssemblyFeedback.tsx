import { createContext, use, useCallback, useEffect, useState, type ReactNode } from 'react';
import { type QueryClient, useQuery } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import { ApiError, authedFetch, readJson, type AuthenticatedRequest, type Schemas } from '../../api/client';
import { Icon } from '../../shared/ui';
import { getContainerOmpConfigStatus } from './agentconfig/api';
import { getCatalogActivationStatus } from './catalog/api';
import { assemblyReloadSummary } from './AssemblyReload';

const labels = { skills: 'Skill 模板', catalog: 'Codex 模型目录', omp: 'OMP 配置' };
type AssemblyKind = keyof typeof labels;
type Ticket = { kind: AssemblyKind; workerId: string; workerName: string; operationId: string };
type Scope = NonNullable<AuthenticatedRequest['scope']>;
type Tracked = Ticket & { scope: Scope; startedAt: number };
type Outcome = { status: 'succeeded' | 'failed' | 'partial' | 'unknown'; reason?: string; operation?: Schemas['InjectionOperation']; nativeStatus?: Schemas['CatalogActivationStatus'] | Schemas['OMPApplyStatus'] };
type Result = { status: 'pending' } | Outcome;
type Entry = Tracked & { outcome?: Outcome };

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
  const dismiss = useCallback((operationId: string) => {
    setEntries((items) => items.filter((entry) => entry.operationId !== operationId));
  }, []);
  const finish = useCallback((ticket: Tracked, outcome: Outcome) => {
    setEntries((items) => items.map((item) => item === ticket ? { ...item, outcome } : item));
    if (scope !== ticket.scope) return;
    const { kind, workerId } = ticket;
    if (kind === 'skills') {
      void pageClient.invalidateQueries({ queryKey: ['worker-skill-inventory', workerId] });
    } else {
      void pageClient.invalidateQueries({ queryKey: [kind === 'catalog' ? 'catalog-activation' : 'omp-apply', workerId], refetchType: 'none' });
      if (outcome.nativeStatus) {
        pageClient.setQueryData([kind === 'catalog' ? 'catalog-activation' : 'omp-apply', workerId, ticket.operationId], outcome.nativeStatus);
      }
      void pageClient.invalidateQueries({ queryKey: ['environment', workerId] });
    }
  }, [pageClient, scope]);

  function track(ticket: Ticket) {
    const entry = { ...ticket, scope, startedAt: Date.now() };
    setEntries((items) => [...items.filter((item) => !(item.outcome && item.scope === scope && item.workerId === ticket.workerId && item.kind === ticket.kind)), entry]);
  }
  return <Feedback value={{ scope, track, pending: (id, kind) => entries.some((item) => !item.outcome && item.scope === scope && item.workerId === id && (!kind || item.kind === kind)) }}>
    {entries.length > 0 ? <div className="assembly-notices stack" aria-label="装配操作通知">
      {entries.map((item) => {
        const { operationId, workerId, workerName, kind, outcome } = item;
        const title = `${workerName} · ${labels[kind]}`;
        if (!outcome) return <div className="banner banner-info" role="status" key={operationId}>
          <Watch ticket={item} onFinish={finish} />
          <Icon name="refresh" />
          <span>{title}：处理中</span>
        </div>;
        const { operation } = outcome;
        const message = { succeeded: '操作完成', failed: '应用失败', partial: '部分结果待核实', unknown: '结果无法确认' }[outcome.status];
        const success = outcome.status === 'succeeded';
        const search = new URLSearchParams({ tab: kind === 'skills' ? 'resources' : 'agents' });
        if (item.scope === 'management') search.set('scope', 'management');
        return <div className={success ? 'banner banner-info' : outcome.status === 'failed' ? 'banner banner-error assembly-notice-error' : 'banner banner-warning'} role={success ? 'status' : 'alert'} key={operationId}>
          <Icon name={success ? 'check' : 'alert'} />
          <div>
            <div>{title}：{message}</div>
            {operation || outcome.reason ? <details className="error-details"><summary>操作详情</summary>
              {outcome.reason && <div>{outcome.reason}</div>}
            {operation ? <>
              {operation.items?.length ? <ul>{operation.items.map((file) => <li key={file.directory}>
                <code>{file.directory}</code> · {file.status === 'succeeded' ? '目录已写入' : file.status === 'failed' ? '目录写入失败' : '目录写入结果未知'}
              </li>)}</ul> : <div>{outcome.status === 'succeeded' ? '没有待写入的目录。' : '目录写入结果未知。'}</div>}
              {operation.reload ? <div>{assemblyReloadSummary(operation.reloadStatus)}</div> : null}
            </> : null}
            </details> : null}
            <Link to={`/environments/${encodeURIComponent(workerId)}?${search}`}>查看环境</Link>
          </div>
          {outcome.status === 'unknown' ? <button type="button" className="btn btn-ghost btn-small" onClick={() => {
            setEntries((items) => items.map((entry) => entry.operationId === operationId ? { ...entry, outcome: undefined, startedAt: Date.now() } : entry));
          }}>回读操作状态</button> : null}
          <NoticeClose operationId={operationId} title={title} autoDismiss={success} dismiss={dismiss} />
        </div>;
      })}
    </div> : null}
    {children}
  </Feedback>;
}

function NoticeClose({ operationId, title, autoDismiss, dismiss }: {
  operationId: string; title: string; autoDismiss: boolean; dismiss: (id: string) => void;
}) {
  useEffect(() => {
    if (!autoDismiss) return;
    const timer = window.setTimeout(() => dismiss(operationId), 3000);
    return () => window.clearTimeout(timer);
  }, [autoDismiss, dismiss, operationId]);
  return <button type="button" className="btn btn-ghost btn-icon-only assembly-notice-close"
    aria-label={`关闭通知：${title}`} onClick={() => dismiss(operationId)}>
    <Icon name="x" size={14} />
  </button>;
}

function Watch({ ticket, onFinish }: { ticket: Tracked; onFinish: (ticket: Tracked, outcome: Outcome) => void }) {
  const result = useQuery({
    queryKey: ['assembly-feedback', ticket.scope, ticket.workerId, ticket.kind, ticket.operationId, ticket.startedAt],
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
    else if (result.data && result.data.status !== 'pending') onFinish(ticket, result.data);
  }, [onFinish, result.data, result.error, result.isError, ticket]);
  return null;
}

async function readStatus(ticket: Tracked, signal: AbortSignal): Promise<Result> {
  if (Date.now() - ticket.startedAt >= 300_000) return { status: 'unknown', reason: '等待结果超时。' };
  const { kind, workerId, operationId, scope } = ticket;
  const init = { scope, signal };
  if (kind === 'skills') {
    const { operation } = await readJson<Schemas['WorkerSkills']>(await authedFetch(`/v1/containers/${encodeURIComponent(workerId)}/skills`, init));
    if (operation?.id !== operationId) return { status: 'unknown', reason: '未找到本次操作的结果。' };
    if (operation.status === 'accepted' || operation.status === 'dispatched') return { status: 'pending' };
    return { status: operation.status === 'completed' ? 'succeeded' : operation.status, operation };
  }
  const state = kind === 'catalog'
    ? await getCatalogActivationStatus(workerId, operationId, init)
    : await getContainerOmpConfigStatus(workerId, operationId, init);
  if (state.operationId !== operationId || state.status === 'none') return { status: 'unknown', reason: '未找到本次操作的结果。' };
  if (state.status === 'activating' || state.status === 'applying') return { status: 'pending' };
  if (state.status === 'activated') return { status: 'succeeded', nativeStatus: state };
  const { result } = state;
  const stageReason = result && (result.file.reason || result.discovery.reason ||
    result.directories.find((item) => item.reason)?.reason || result.sessions.find((item) => item.reason)?.reason);
  return { status: state.status, reason: state.failedReason || stageReason, nativeStatus: state };
}
