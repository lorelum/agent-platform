import { useState } from 'react';
import type { FormEvent } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';
import { listAllContainers } from '../environments/api';
import { InstructionsPanel } from './InstructionsPanel';
import { listInstructions } from './instructions-api';
import { Dialog, EmptyState, ErrorBanner, Icon, Loading, SelectMenu, useEditorDismiss } from '../../shared/ui';
import './config-pages.css';

export default function Instructions() {
  const query = useQuery({
    queryKey: ['instructions'],
    queryFn: listInstructions,
  });
  const [keyword, setKeyword] = useState('');
  const [editing, setEditing] = useState<Schemas['InstructionWrite'] & { id?: string } | null>(null);
  const [deleting, setDeleting] = useState<Schemas['Instruction'] | null>(null);
  const [injecting, setInjecting] = useState<Schemas['Instruction'] | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const items = query.data?.items ?? [];
  const original = items.find((item) => item.id === editing?.id);
  const dirty = editing !== null && (
    editing.name !== (original?.name ?? '') || editing.agent !== (original?.agent ?? 'codex') ||
    editing.content !== (original?.content ?? '')
  );
  const { dismiss, protection } = useEditorDismiss(dirty, busy, () => setEditing(null));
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
      await readJson(await authedFetch(editing.id ? `/v1/instructions/${editing.id}` : '/v1/instructions', {
        method: editing.id ? 'PUT' : 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          name: editing.name,
          agent: editing.agent,
          content: editing.content,
          revision: editing.revision,
        }),
      }));
      setEditing(null);
      await query.refetch();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  async function remove() {
    if (!deleting) return;
    setBusy(true);
    setError(null);
    try {
      const response = await authedFetch(`/v1/instructions/${deleting.id}`, { method: 'DELETE' });
      if (!response.ok) await readJson(response);
      setDeleting(null);
      await query.refetch();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="page instructions-page">
      <div className="page-head">
        <h2>用户指令</h2>
        {items.length > 0 || !query.isSuccess ? (
          <button type="button" className="btn btn-primary" onClick={create}>
            <Icon name="plus" size={15} /> 新建配置
          </button>
        ) : null}
      </div>
      <div className="toolbar">
        <label className="search-field">
          <Icon name="search" size={15} />
          <input
            value={keyword}
            onChange={(event) => setKeyword(event.target.value)}
            placeholder="搜索名称或 ID"
            aria-label="搜索用户指令"
          />
        </label>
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
      <ErrorBanner error={query.error} />
      {query.isPending ? (
        <Loading />
      ) : query.isError && !query.data ? null : visible.length === 0 ? (
        <EmptyState icon={items.length === 0 ? 'instructions' : 'search'}>
          <strong>{items.length === 0 ? '暂无用户指令' : '没有匹配的配置'}</strong>
          {items.length === 0 ? <p>集中管理 Codex 和 OMP 的用户指令，按需应用到环境。</p> : null}
          {items.length === 0 ? (
            <button type="button" className="btn btn-primary" onClick={create}>
              <Icon name="plus" /> 新建配置
            </button>
          ) : (
            <button type="button" className="btn" onClick={() => setKeyword('')}>
              清空搜索
            </button>
          )}
        </EmptyState>
      ) : (
        <div className="table-scroll">
          <table className="table">
            <thead>
              <tr>
                <th>名称</th>
                <th>Agent</th>
                <th>原生文件名</th>
                <th aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {visible.map((item) => (
                <tr key={item.id}>
                  <td>
                    <button
                      type="button"
                      className="config-name"
                      onClick={() => { setError(null); setEditing(item); }}
                    >
                      <span className="resource-name">{item.name}</span>
                      <span className="resource-id mono">{item.id}</span>
                    </button>
                  </td>
                  <td>
                    <span className="badge instruction-agent">
                      {item.agent === 'omp' ? 'OMP' : 'Codex'}
                    </span>
                  </td>
                  <td className="mono">AGENTS.md</td>
                  <td className="table-actions">
                    <div className="row">
                      <button type="button" className="btn btn-small" onClick={() => setInjecting(item)}>
                        <Icon name="upload" size={14} /> 注入
                      </button>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => { setError(null); setEditing(item); }}
                      >
                        <Icon name="edit" size={14} /> 编辑
                      </button>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small config-danger"
                        aria-label={`删除用户指令 ${item.name}`}
                        onClick={() => { setError(null); setDeleting(item); }}
                      >
                        <Icon name="trash" size={14} /> 删除
                      </button>
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {visible.length > 0 ? (
        <p className="list-summary">
          本页 {visible.length} 个配置{needle ? ` · 共 ${items.length} 个` : ''}
        </p>
      ) : null}
      {injecting ? <InjectDialog instruction={injecting} onClose={() => setInjecting(null)} /> : null}
      {editing ? (
        <Dialog
          title={editing.id ? '编辑用户指令' : '新建用户指令'}
          onDismiss={dismiss}
          dismissDisabled={busy}
          wide
          className="instruction-editor"
        >
          {protection}
          <form className="stack" onSubmit={save}>
            <div className="form-row">
              <label className="form-field">
                <span>平台显示名</span>
                <input
                  required
                  maxLength={256}
                  value={editing.name}
                  disabled={busy}
                  onChange={(event) => setEditing({ ...editing, name: event.target.value })}
                />
              </label>
              <div className="form-field">
                <span>适用 Agent</span>
                <SelectMenu
                  ariaLabel="适用 Agent"
                  popupClassName="choice-picker"
                  value={editing.agent}
                  disabled={busy}
                  options={[{ value: 'codex', label: 'Codex' }, { value: 'omp', label: 'OMP' }]}
                  onChange={(agent) => {
                    if (agent === 'codex' || agent === 'omp') setEditing({ ...editing, agent });
                  }}
                />
              </div>
            </div>
            <label className="form-field">
              <span>AGENTS.md</span>
              <textarea
                aria-label="AGENTS.md"
                className="mono"
                rows={16}
                value={editing.content}
                disabled={busy}
                onChange={(event) => setEditing({ ...editing, content: event.target.value })}
              />
            </label>
            <ErrorBanner error={error} />
            <div className="dialog-actions">
              <button type="button" className="btn" disabled={busy} onClick={dismiss}>
                取消
              </button>
              <button type="submit" className="btn btn-primary" disabled={busy || !editing.name.trim()}>
                {busy ? '保存中…' : '保存'}
              </button>
            </div>
          </form>
        </Dialog>
      ) : null}
      {deleting ? (
        <Dialog title="删除用户指令" onDismiss={() => setDeleting(null)} dismissDisabled={busy}>
          <div className="stack">
            <p>删除「{deleting.name}」？</p>
            <ErrorBanner error={error} />
            <div className="dialog-actions">
              <button type="button" className="btn" disabled={busy} onClick={() => setDeleting(null)}>
                取消
              </button>
              <button type="button" className="btn btn-danger" disabled={busy} onClick={() => void remove()}>
                {busy ? '删除中…' : '确认删除'}
              </button>
            </div>
          </div>
        </Dialog>
      ) : null}
    </div>
  );
}

function InjectDialog({ instruction, onClose }: { instruction: Schemas['Instruction']; onClose: () => void }) {
  const [selected, setSelected] = useState('');
  const [busy, setBusy] = useState(false);
  const environments = useQuery({ queryKey: ['containers', 'instruction-injection-targets'], queryFn: listAllContainers });
  const targets = (environments.data ?? []).filter((item) => item.status === 'running' && item.agents?.includes(instruction.agent));
  const target = targets.find((item) => item.id === selected);
  return <Dialog title={`注入用户指令 · ${instruction.name}`} onDismiss={onClose} dismissDisabled={busy} wide className="skill-inject-dialog"><div className="stack">
    <label className="form-field"><span>目标环境</span><SelectMenu ariaLabel="选择目标环境" value={selected} onChange={setSelected} disabled={busy} placeholder="选择环境" searchable options={targets.map((item) => ({ value: item.id, label: item.name, triggerLabel: item.name, searchText: `${item.name} ${item.id}` }))} /></label>
    <ErrorBanner error={environments.error} />
    {environments.isPending ? <Loading /> : environments.isSuccess && !targets.length ? <p className="muted">暂无安装 {instruction.agent === 'omp' ? 'OMP' : 'Codex'} 的运行中环境</p> : null}
    <InstructionsPanel key={selected} id={selected} running={!!target} agents={target?.agents ?? []} lockedInstruction={instruction} onBusyChange={setBusy} onCancel={onClose} />
  </div></Dialog>;
}
