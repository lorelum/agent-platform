import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { getContainer } from './api';
import { getResidentCandidate } from '../runtime-assets/api';
import { Dialog, ErrorBanner, Field } from '../../shared/ui';

export function RuntimeCombinationCard({ detail }: {
  detail: Pick<Schemas['ContainerDetail'], 'id' | 'agents' | 'resident'>;
}) {
  const { id } = detail;
  const combination = detail.resident?.combination;
  const client = useQueryClient();
  const [updating, setUpdating] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  const [request, setRequest] = useState<{ path: string; init: RequestInit } | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const candidate = useQuery({ queryKey: ['resident-candidate'], queryFn: getResidentCandidate, enabled: updating });

  async function update() {
    setBusy(true); setError(null);
    try {
      let pending = request;
      if (!pending) {
        const current = await getContainer(id);
        pending = {
          path: `/v1/containers/${id}/runtime-update`,
          init: {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'Idempotency-Key': crypto.randomUUID() },
            body: JSON.stringify({ revision: current.version, maintenance: true }),
          },
        };
        setRequest(pending);
      }
      await readJson(await authedFetch(pending.path, pending.init));
      setRequest(null); setUpdating(false);
      void client.invalidateQueries({ queryKey: ['environment', id] });
      await client.invalidateQueries({ queryKey: ['worker-skills', id] });
    } catch (err) {
      if (err instanceof ApiError && err.status >= 400 && err.status < 500) setRequest(null);
      setError(err);
    } finally { setBusy(false); }
  }

  return <section className="card stack">
    <div className="section-head">
      <h3>运行组合</h3>
    </div>
    <ErrorBanner error={updating ? null : error} />
    <div className="env-facts">
      <Field label="实际 Agents">{detail.agents?.length ? detail.agents.join(' + ') : '—'}</Field>
      <Field label="固定组合">{combination ? Object.keys(combination.agents).join(' + ') || '—' : '旧实例未切换'}</Field>
      <Field label="基座">{combination ? `${combination.base.repository}@${combination.base.tag}` : '—'}</Field>
    </div>
    <div className="row">
      <button className="btn" disabled={busy} onClick={() => { setUpdating(true); setConfirmed(false); }}>更新运行组合</button>
    </div>
    {updating ? <Dialog title="更新运行组合" onDismiss={() => setUpdating(false)} dismissDisabled={busy}><div className="stack">
      <p>更新基座和 Agent 并重建环境；保留持久数据和身份，未持久化的文件将丢失。</p>
      <ErrorBanner error={error ?? candidate.error} />
      {candidate.data ? <ul>{[candidate.data.base, ...Object.values(candidate.data.agents)].map((image) => <li key={image.repository}><code>{image.repository}:{image.tag}</code></li>)}</ul> : null}
      <details className="env-disclosure"><summary>旧环境迁移</summary><div className="env-disclosure-body"><button className="btn" disabled={busy} onClick={async () => {
        setBusy(true); setError(null);
        try { await readJson(await authedFetch(`/v1/containers/${id}/facts`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' })); }
        catch (err) { setError(err); } finally { setBusy(false); }
      }}>登记现有环境</button></div></details>
      <label className="confirm-check"><input type="checkbox" checked={confirmed} onChange={(event) => setConfirmed(event.target.checked)} />我确认中断会话，并接受未持久化文件丢失</label>
      <div className="dialog-actions">
        <button className="btn" disabled={busy} onClick={() => setUpdating(false)}>取消</button>
        <button className="btn btn-danger" disabled={busy || !confirmed || !candidate.data} onClick={() => void update()}>确认更新</button>
      </div>
    </div></Dialog> : null}
  </section>;
}
