import { useState, type ReactElement } from 'react';
import { Link } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import { ErrorBanner, Icon, Loading, statusLabel } from '../../shared/ui';
import { injectionTargets } from '../assembly/injection-targets';
import {
  profileList, profileRoute, profileWorkers, revisionLabel, sourceLabel, useAssignment, workerProfiles, workerRoute, workerRuntime,
  type Assignment, type Profile, type Runtime,
} from './api';
import Automation from './Automation';
import { Capabilities } from './Capabilities';
import { ImpactDialog } from './ImpactDialog';
import './custom-agents.css';
import './assignments.css';

function useAssignmentsEditor() {
  const change = useAssignment();
  const [removing, setRemoving] = useState<Assignment | null>(null);
  return {
    busy: change.isPending,
    error: removing ? null : change.error,
    add: (workerId: string, profileId: string) => change.mutate({ workerId, profileId, add: true }),
    remove: (assignment: Assignment) => { change.reset(); setRemoving(assignment); },
    dialog: removing && <ImpactDialog target={removing} busy={change.isPending} error={change.error}
      onCancel={() => { change.reset(); setRemoving(null); }}
      onConfirm={() => change.mutate({ workerId: removing.workerId, profileId: removing.profileId, add: false }, { onSuccess: () => setRemoving(null) })} />,
  };
}

function SelectionList({ label, rows, loading, empty }: {
  label: string; rows: ReactElement[]; loading: boolean; empty: boolean;
}) {
  return <>
    {rows.length > 0 && <ul className="assignment-choices" aria-label={label}>{rows}</ul>}
    {loading && <Loading />}
    {!loading && empty && !rows.length && <p className="ca-empty">暂无{label}</p>}
  </>;
}

function Choice({ to, name, meta, selected = false, disabled, onSelect }: {
  to: string; name: string; meta: string; selected?: boolean; disabled: boolean; onSelect: () => void;
}) {
  const action = `${selected ? '移除' : '添加'} ${name}`;
  return <li className="assignment-choice" data-selected={selected}>
    <button type="button" aria-label={action} aria-pressed={selected} title={action} disabled={disabled} onClick={onSelect}>
      <span className="assignment-mark"><Icon name={selected ? 'check' : 'plus'} size={14} /></span>
      <span className="assignment-identity"><strong>{name}</strong><small>{meta}</small></span>
    </button>
    <Link to={to} className="assignment-open" aria-label={`查看 ${name}`} title={`查看 ${name}`}><Icon name="arrow-right" size={14} /></Link>
  </li>;
}

export function ProfileWorkers({ profile, ownerId, tab }: { profile: Profile; ownerId?: string; tab: 'workers' | 'automation' }) {
  const assigned = useQuery(profileWorkers(profile.id));
  const containers = useQuery(injectionTargets);
  const edit = useAssignmentsEditor();
  const enabled = containers.data?.filter(w => w.ownerUserId === ownerId && w.customEnabled);
  if (tab === 'automation') {
    const enabledIds = new Set(enabled?.map(w => w.id));
    const workers = assigned.isSuccess && containers.isSuccess ? assigned.data.filter(a => enabledIds.has(a.workerId)) : [];
    return <><ErrorBanner error={assigned.error ?? containers.error} />{assigned.isPending || containers.isPending ? <Loading />
      : <Automation profileId={profile.id} workers={workers} />}</>;
  }
  const assignedIds = new Set(assigned.data?.map(a => a.workerId));
  const rows = (assigned.data ?? []).map(a => (
    <Choice key={a.workerId} to={workerRoute(a.workerId)} name={a.workerName || a.workerId} meta={`r${a.revision}`}
      selected disabled={edit.busy || assigned.isError} onSelect={() => edit.remove(a)} />
  ));
  if (assigned.isSuccess && containers.isSuccess) {
    for (const w of enabled ?? []) {
      if (!assignedIds.has(w.id)) rows.push(<Choice key={w.id} to={workerRoute(w.id)} name={w.name || w.id}
        meta={statusLabel(w.status)} disabled={edit.busy} onSelect={() => edit.add(w.id, profile.id)} />);
    }
  }
  return <div className="ca-assignment-view">
    <ErrorBanner error={assigned.error ?? containers.error ?? edit.error} />
    <SelectionList label="使用环境" rows={rows} loading={assigned.isPending || containers.isPending}
      empty={assigned.isSuccess && containers.isSuccess} />
    {edit.dialog}
  </div>;
}

const runtimeLabels: Record<Runtime['state'], string> = {
  disabled: '创建时未启用', waiting_for_worker: '等待 Worker 确认', ready: '已就绪', incompatible: '不兼容',
};
export function WorkerAgents({ workerId }: { workerId: string }) {
  const runtime = useQuery(workerRuntime(workerId));
  const assigned = useQuery(workerProfiles(workerId));
  const list = useQuery({ ...profileList(), enabled: !!runtime.data?.enabled });
  const edit = useAssignmentsEditor();
  const assignedIds = new Set(assigned.data?.map(a => a.profileId));
  const rows = (assigned.data ?? []).map(a => (
    <Choice key={a.profileId} to={profileRoute(a.profileId)} name={a.name} meta={`${sourceLabel[a.source]} · r${a.revision}`}
      selected disabled={edit.busy || assigned.isError} onSelect={() => edit.remove(a)} />
  ));
  if (runtime.isSuccess && runtime.data.enabled && list.isSuccess && assigned.isSuccess) {
    for (const p of list.data) {
      if (!assignedIds.has(p.id)) rows.push(<Choice key={p.id} to={profileRoute(p.id)} name={p.name}
        meta={`${sourceLabel[p.source]} · ${revisionLabel(p)}`} disabled={edit.busy} onSelect={() => edit.add(workerId, p.id)} />);
    }
  }

  return <><section className="card stack ca-worker">
    <header className="ca-section-head">
      <div className="ca-heading"><h3>自定义助手</h3>
        {runtime.data && <span className={`ca-state ca-state-${runtime.data.state}`}>{runtimeLabels[runtime.data.state]}</span>}
      </div>
      <Link className="ca-text-link" to="/custom-agents">配置库<Icon name="arrow-right" size={14} /></Link>
    </header>
    <ErrorBanner error={runtime.error ?? assigned.error ?? list.error ?? edit.error} />
    {runtime.data?.state === 'incompatible' && runtime.data.reason && <p className="ca-meta">{runtime.data.reason}</p>}
    <SelectionList label="此 Worker 的助手" rows={rows}
      loading={assigned.isPending || runtime.isPending || (!!runtime.data?.enabled && list.isPending)}
      empty={assigned.isSuccess && runtime.isSuccess && (!runtime.data.enabled || list.isSuccess)} />
  </section><Capabilities workerId={workerId} />
    {edit.dialog}
  </>;
}
