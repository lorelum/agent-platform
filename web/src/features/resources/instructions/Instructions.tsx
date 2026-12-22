import { useState } from 'react';
import type { FormEvent } from 'react';
import { useQuery } from '@tanstack/react-query';
import { useSearchParams } from 'react-router-dom';
import type { Schemas } from '@/api/client';
import { authedFetch, readJson } from '@/api/client';
import { injectionTargets } from '@/api/containers';
import { InstructionsPanel } from './InstructionsPanel';
import { listInstructions } from './api';
import { PublicCopyUpdate, ResourceWorkspace, SharedRecommendations } from '@/features/resources/ResourceLibrary';
import { InstructionDialog } from '@/features/resources/ResourceDialogs';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { FormField, SearchInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading } from '@/components/Layout';
import { ConfirmDialog, Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';

export default function Instructions() {
  const [params] = useSearchParams();
  const view = params.get('view');
  const query = useQuery({
    queryKey: ['instructions'],
    queryFn: listInstructions,
    enabled: view !== 'shared',
  });
  const [keyword, setKeyword] = useState('');
  const [editing, setEditing] = useState<(Schemas['InstructionWrite'] & { id?: string }) | null>(null);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [confirmDelete, setConfirmDelete] = useState<Schemas['Instruction'] | null>(null);
  const [deleteError, setDeleteError] = useState<unknown>(null);
  const [injecting, setInjecting] = useState<Schemas['Instruction'] | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const toast = useToast();
  const items = query.data?.items ?? [];
  const dismiss = () => {
    if (!busy) setEditing(null);
  };
  const needle = keyword.trim().toLowerCase();
  const visible = items.filter((item) => `${item.name} ${item.id}`.toLowerCase().includes(needle));

  function create() {
    setError(null);
    setEditing({ name: '', agent: 'codex', content: '', revision: 0 });
  }

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!editing) return;
    setBusy(true);
    setError(null);
    try {
      await readJson(
        await authedFetch(editing.id ? `/v1/instructions/${editing.id}` : '/v1/instructions', {
          method: editing.id ? 'PUT' : 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            name: editing.name,
            agent: editing.agent,
            content: editing.content,
            revision: editing.revision,
          }),
        }),
      );
      setEditing(null);
      await query.refetch();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  async function remove(item: Schemas['Instruction']) {
    setDeletingId(item.id);
    setDeleteError(null);
    try {
      const response = await authedFetch(`/v1/instructions/${item.id}`, { method: 'DELETE' });
      if (!response.ok) await readJson(response);
      setConfirmDelete(null);
      await query.refetch();
      toast.success(`已删除用户指令「${item.name}」`);
    } catch (err) {
      setDeleteError(err);
    } finally {
      setDeletingId(null);
    }
  }

  const createAction = (
    <button type="button" className="btn btn-primary" onClick={create}>
      <Icon name="plus" size={15} />
      新建指令
    </button>
  );

  return (
    <ResourceWorkspace kind="instruction" actions={items.length ? createAction : null}>
      {items.length > 0 || keyword.trim() !== '' || Boolean(query.error) ? (
        <div className="page-toolbar">
          <SearchInput
            value={keyword}
            onChange={setKeyword}
            placeholder="搜索名称或 ID"
            ariaLabel="搜索用户指令"
          />
          <button
            type="button"
            className="btn btn-ghost btn-icon-only btn-refresh"
            aria-label="刷新用户指令"
            title="刷新用户指令"
            onClick={() => void query.refetch()}
            disabled={query.isFetching}
          >
            <Icon name="refresh" size={14} className={query.isFetching ? 'spin' : undefined} />
          </button>
        </div>
      ) : null}
      <ErrorBanner error={(!editing ? error : null) ?? query.error} />
      {query.isPending ? (
        <Loading />
      ) : query.isError && !query.data ? null : visible.length === 0 ? (
        <div className="stack">
          <EmptyState icon={items.length === 0 ? 'instructions' : 'search'}>
            <h3>{items.length === 0 ? '暂无用户指令' : '没有匹配的配置'}</h3>
            {items.length === 0 ? <p>给 Agent 注入全局工作规范 AGENTS.md。</p> : null}
            {!items.length ? (
              createAction
            ) : (
              <button type="button" className="btn" onClick={() => setKeyword('')}>
                清空搜索
              </button>
            )}
          </EmptyState>
          {items.length === 0 ? <SharedRecommendations kind="instruction" /> : null}
        </div>
      ) : (
        <div className="table-wrap">
          <table className="table">
            <thead>
              <tr>
                <th>名称</th>
                <th>Agent</th>
                <th>原生文件名</th>
                <th>版本</th>
                <th className="col-actions" aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {visible.map((item) => (
                <tr key={item.id}>
                  <td>
                    <button
                      type="button"
                      className="table-primary-btn"
                      onClick={() => {
                        setError(null);
                        setEditing(item);
                      }}
                    >
                      <span className="table-primary-title" style={{ fontWeight: 'var(--weight-medium)' }}>
                        {item.name}
                      </span>
                      <span className="mono muted small">{item.id}</span>
                    </button>
                  </td>
                  <td>
                    <span className="chip">{item.agent === 'omp' ? 'OMP' : 'Codex'}</span>
                  </td>
                  <td className="mono muted small">AGENTS.md</td>
                  <td>
                    <span className="chip mono">v{item.revision}</span>
                  </td>
                  <td className="col-actions">
                    <div className="table-actions">
                      <PublicCopyUpdate kind="instruction" id={item.id} name={item.name} copyStatus={item.publicCopyStatus} />
                      <button type="button" className="btn btn-ghost btn-small" onClick={() => setInjecting(item)}>
                        <Icon name="upload" size={14} /> 注入
                      </button>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => {
                          setError(null);
                          setEditing(item);
                        }}
                      >
                        <Icon name="edit" size={14} /> 编辑
                      </button>
                      <ActionButton
                        icon="trash"
                        label="删除"
                        busyLabel="删除中…"
                        ariaLabel={`删除用户指令 ${item.name}`}
                        disabled={deletingId !== null}
                        busy={deletingId === item.id}
                        onClick={() => {
                          setDeleteError(null);
                          setConfirmDelete(item);
                        }}
                      />
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {injecting ? <InjectDialog instruction={injecting} onClose={() => setInjecting(null)} /> : null}
      {editing ? (
        <InstructionDialog
          value={editing}
          onChange={setEditing}
          onSubmit={save}
          onClose={dismiss}
          busy={busy}
          error={error}
        />
      ) : null}
      {confirmDelete ? (
        <ConfirmDialog
          title={`删除用户指令「${confirmDelete.name}」？`}
          description="删除后无法恢复，已注入环境的副本不受影响。"
          confirmLabel="确认删除"
          busyLabel="删除中…"
          tone="danger"
          busy={deletingId === confirmDelete.id}
          error={deleteError}
          onCancel={() => {
            if (!deletingId) {
              setConfirmDelete(null);
              setDeleteError(null);
            }
          }}
          onConfirm={() => void remove(confirmDelete)}
        />
      ) : null}
    </ResourceWorkspace>
  );
}

function InjectDialog({ instruction, onClose }: { instruction: Schemas['Instruction']; onClose: () => void }) {
  const [selected, setSelected] = useState('');
  const [busy, setBusy] = useState(false);
  const environments = useQuery(injectionTargets);
  const targets = (environments.data ?? []).filter(
    (item) => item.status === 'running' && item.agents?.includes(instruction.agent),
  );
  const target = targets.find((item) => item.id === selected);

  return (
    <Dialog title={`注入用户指令 · ${instruction.name}`} size="compact" onDismiss={onClose} dismissDisabled={busy}>
      <div className="stack">
        <FormField label="目标环境">
          <SelectMenu
            ariaLabel="选择目标环境"
            value={selected}
            onChange={setSelected}
            disabled={busy}
            placeholder="选择环境"
            searchable
            options={targets.map((item) => ({
              value: item.id,
              label: item.name,
              triggerLabel: item.name,
              searchText: `${item.name} ${item.id}`,
            }))}
          />
        </FormField>
        <ErrorBanner error={environments.error} />
        {environments.isPending ? (
          <Loading />
        ) : environments.isSuccess && !targets.length ? (
          <p className="muted small">暂无安装 {instruction.agent === 'omp' ? 'OMP' : 'Codex'} 的运行中环境</p>
        ) : null}
        <InstructionsPanel
          key={selected}
          id={selected}
          workerName={target?.name}
          running={!!target}
          agents={target?.agents ?? []}
          lockedInstruction={instruction}
          onBusyChange={setBusy}
          onAccepted={onClose}
          onCancel={onClose}
        />
      </div>
    </Dialog>
  );
}
