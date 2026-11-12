import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { Field, SelectMenu } from '../../shared/ui';
import { getWorkerLark, injectWorkerLark, listLarkConfigs } from './lark-api';
import { LarkAuthorizationDialog } from './LarkAuthorizationDialog';

const RESULT = { succeeded: '已确认', failed: '失败', unknown: '未确认' };

export function LarkWorkerPanel({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const client = useQueryClient();
  const native = useQuery({ queryKey: ['worker-lark', detail.id], queryFn: () => getWorkerLark(detail.id), retry: false });
  const configs = useQuery({ queryKey: ['lark-configs'], queryFn: listLarkConfigs });
  const [choice, setChoice] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [result, setResult] = useState<Schemas['LarkDelivery'] | null>(null);
  const [authorizing, setAuthorizing] = useState(false);
  const accepted = native.data?.selection;
  const selected = choice ?? accepted?.id ?? '';
  return <section className="card stack" aria-label="Lark 应用配置">
    <div className="section-head"><h3>Lark 应用</h3><button className="btn btn-small" disabled={busy} onClick={() => { void native.refetch(); void configs.refetch(); }}>刷新状态</button></div>
    <Field label="已接受的选择">{native.isError ? '未确认（读取失败）' : native.isPending ? '读取中…' : accepted ? `${accepted.name} · ${accepted.appId}` : '未注入'}</Field>
    <Field label="投影交付">{native.isError ? '未确认' : RESULT[native.data?.delivery ?? 'unknown']}</Field>
    <Field label="原生采用">{native.isError ? '未确认' : RESULT[native.data?.adoption ?? 'unknown']}</Field>
    <Field label="Lark 用户">{native.isError ? '未确认' : native.data?.user.userName || native.data?.user.openId || (['missing', 'not_configured'].includes(native.data?.user.status ?? '') ? '未授权' : '未确认')}</Field>
    {native.data?.supported === false ? <p role="alert">当前环境不支持热注入，请使用支持固定 Lark Secret 挂载的运行组合。</p> : null}
    {native.isError ? <p role="alert">Lark 状态读取失败，请刷新重试；未确认当前采用状态。</p> : null}
    {native.data?.busy ? <p role="status">Lark 用户登录尚未结束，请先完成或取消授权后再更换或移除应用。</p> : null}
    <Field label="目标应用"><SelectMenu ariaLabel="目标 Lark 应用" value={selected} onChange={setChoice} disabled={busy} options={[{ value: '', label: '不注入（移除选择）' }, ...(configs.data?.items ?? []).filter((item) => item.secretSaved).map((item) => ({ value: item.id, label: `${item.name} · ${item.appId}` }))]} /></Field>
    {configs.isError ? <p role="alert">Lark 配置列表读取失败，请刷新重试。</p> : null}
    {error ? <p role="alert">{error}</p> : null}
    {result ? <p role="status">本次请求：投影交付{RESULT[result.delivery]}；原生采用{RESULT[result.adoption]}。请以上方重新读取的已接受选择与状态为准。</p> : null}
    <div className="row"><button className="btn btn-primary" disabled={busy || detail.status !== 'running' || native.isPending || native.isError || native.data?.supported === false || native.data?.busy || (Boolean(selected) && (configs.isError || !configs.data?.items.some((item) => item.id === selected && item.secretSaved)))} onClick={async () => {
      setBusy(true); setError(''); setResult(null);
      try { setResult(await injectWorkerLark(detail.id, selected)); }
      catch { setError('Lark 注入请求未完成或被拒绝；请确认重新读取的选择与状态后再操作。'); }
      finally {
        setChoice(null);
        await native.refetch();
        await client.invalidateQueries({ queryKey: ['lark-configs'] });
        setBusy(false);
      }
    }}>{busy ? '处理中…' : selected ? '显式注入 / 更换' : '显式移除'}</button>
    <button className="btn" disabled={busy || !accepted || !native.data?.ready || native.isError} onClick={() => setAuthorizing(true)}>用户授权</button></div>
    {detail.status !== 'running' ? <p className="muted">请先唤醒环境，再显式注入、更换或移除应用。</p> : null}
    {authorizing && accepted ? <LarkAuthorizationDialog worker={detail.id} name={accepted.name} onClose={() => { setAuthorizing(false); void native.refetch(); }} /> : null}
  </section>;
}
