import { useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import { ApiError } from '@/api/client';
import { ErrorBanner } from '@/components/Feedback';
import { Loading } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { deleteProfile, profileDeletionImpact, profileDetail, profileList, profileRoute, type Profile } from './api';
import { RunDetail } from './RunResults';

export function DeleteProfileDialog({ profile, onDismiss, onDeleted }: {
  profile: Pick<Profile, 'id' | 'name'>;
  onDismiss: () => void;
  onDeleted: () => void;
}) {
  const client = useQueryClient();
  const [selectedRun, setSelectedRun] = useState<string>();
  const impact = useQuery({ ...profileDeletionImpact(profile.id), refetchOnMount: 'always' });
  const remove = useMutation({
    mutationFn: (revision: number) => deleteProfile(profile.id, revision),
    onSuccess: () => {
      client.setQueryData(profileList().queryKey, (rows) => rows?.filter((row) => row.id !== profile.id));
      client.removeQueries({ queryKey: profileDetail(profile.id).queryKey, exact: true });
      void client.invalidateQueries({ queryKey: ['custom-agents'] });
      onDeleted();
    },
    onError: (err) => {
      if (err instanceof ApiError && (err.status === 409 || err.status === 404)) void impact.refetch();
    },
  });
  const data = impact.isSuccess && !impact.isFetching ? impact.data : undefined;
  const blocked = data && (data.workers.length + data.eventRuleIds.length + data.scheduleIds.length + data.activeRunIds.length > 0);
  const route = profileRoute(profile.id);

  return (
    <Dialog title={`删除 ${profile.name}？`} onDismiss={onDismiss} dismissDisabled={remove.isPending}>
      <div className="stack">
        <p className="muted small">
          此配置将从目录移除，不能再分配、发布或运行，配置 ID 不可重复使用。保留历史 Run、产物和已发布版本；未发布的修改不会保存。
        </p>
        <ErrorBanner error={remove.error ?? impact.error} />
        {remove.error instanceof ApiError && remove.error.status === 409 ? (
          <p className="small" role="status">配置版本或依赖已变化，请核对最新影响范围，再确认删除。</p>
        ) : null}
        {impact.isFetching ? (
          <Loading label="正在读取删除影响…" />
        ) : data ? (
          <>
            <p className="muted small"><code className="mono">{profile.id}</code> · r{data.revision}</p>
            {blocked ? (
              <section className="stack-sm">
                <h4 className="small" style={{ fontWeight: 'var(--weight-semibold)' }}>解除依赖后才能删除</h4>
                <ul className="resource-list ca-impact-list">
                  {data.workers.map((w) => (
                    <li className="resource-row" key={w.workerId}>
                      <span className="muted small">使用环境</span>
                      <strong>{w.workerName || w.workerId}</strong>
                    </li>
                  ))}
                  {data.scheduleIds.map((id) => (
                    <li className="resource-row" key={id}>
                      <span className="muted small">已启用计划</span>
                      <code className="mono">{id}</code>
                    </li>
                  ))}
                  {data.eventRuleIds.map((id) => (
                    <li className="resource-row" key={id}>
                      <span className="muted small">已启用事件规则</span>
                      <code className="mono">{id}</code>
                    </li>
                  ))}
                  {data.activeRunIds.map((id) => (
                    <li className="resource-row" key={id}>
                      <span className="muted small">进行中的 Run</span>
                      <button type="button" className="btn btn-small btn-ghost mono" onClick={() => setSelectedRun(id)}>{id}</button>
                    </li>
                  ))}
                </ul>
                {selectedRun ? (
                  <Dialog title="运行结果" wide onDismiss={() => setSelectedRun(undefined)}>
                    <RunDetail id={selectedRun} />
                  </Dialog>
                ) : null}
                <div className="row">
                  {data.workers.length > 0 ? <Link className="btn btn-small" to={`${route}?panel=workers`} onClick={onDismiss}>解除环境分配</Link> : null}
                  {data.scheduleIds.length + data.eventRuleIds.length > 0 ? <Link className="btn btn-small" to={`${route}?tab=automation`} onClick={onDismiss}>暂停自动化</Link> : null}
                  <button type="button" className="btn btn-small" onClick={() => void impact.refetch()}>重新检查</button>
                </div>
              </section>
            ) : (
              <p className="muted small">没有环境分配、已启用的自动化或进行中的 Run。</p>
            )}
          </>
        ) : (
          <div>
            <button type="button" className="btn" onClick={() => void impact.refetch()}>重新读取影响范围</button>
          </div>
        )}
        <div className="dialog-actions">
          <button type="button" className="btn" disabled={remove.isPending} onClick={onDismiss}>取消</button>
          <button
            type="button"
            className="btn btn-danger"
            disabled={!data || blocked || remove.isPending}
            onClick={() => { if (data && !blocked) remove.mutate(data.revision); }}
          >
            {remove.isPending ? '删除中…' : '确认删除'}
          </button>
        </div>
      </div>
    </Dialog>
  );
}
