import type { FormEvent, ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Agent, Schemas } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { listResidentAgents } from '@/features/runtime-assets/api';
import { ErrorBanner } from '@/components/Feedback';
import { ToggleSwitch } from '@/components/Switch';
import { Icon } from '@/components/Icon';
import { Disclosure, Field } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import type { PluginEntry, PluginSource } from '@/features/resources/plugins/api';

type InstructionValue = Schemas['InstructionWrite'] & { id?: string };
export type ValuePair = { key: string; value: string };
type MCPSource = Schemas['MCPSource'];

export const mcpAgents: readonly Agent[] = ['codex', 'omp'];
export type MCPAgent = Agent;
const mcpAgentLabels: Record<MCPAgent, string> = { codex: 'Codex', omp: 'OMP' };

export function MCPAgentChoices({ agents, selected, onChange, disabled }: {
  agents: readonly MCPAgent[];
  selected: readonly MCPAgent[];
  onChange: (value: MCPAgent[]) => void;
  disabled: boolean;
}) {
  if (agents.length === 1) return <Field label="目标 Agent">{mcpAgentLabels[agents[0]]}</Field>;
  if (!agents.length) return null;
  return (
    <fieldset className="stack-sm" disabled={disabled} style={{ border: 0, margin: 0, padding: 0 }}>
      <legend className="field-label" style={{ marginBottom: 6 }}>目标 Agent</legend>
      <div className="agent-option-grid">
        {agents.map((agent) => {
          const isChecked = selected.includes(agent);
          return (
            <label
              className={`selection-card${isChecked ? ' selected' : ''}`}
              key={agent}
              style={{ alignItems: 'center', justifyContent: 'space-between' }}
            >
              <span>{mcpAgentLabels[agent]}</span>
              <input
                type="checkbox"
                checked={isChecked}
                onChange={(event) => {
                  onChange(event.target.checked ? [...selected, agent] : selected.filter((value) => value !== agent));
                }}
              />
            </label>
          );
        })}
      </div>
    </fieldset>
  );
}

export function InstructionDialog({ value, onChange, onSubmit, onClose, busy = false, error }: {
  value: InstructionValue;
  onChange?: (value: InstructionValue) => void;
  onSubmit?: (event: FormEvent<HTMLFormElement>) => void;
  onClose: () => void;
  busy?: boolean;
  error?: unknown;
}) {
  const residentAgentsQuery = useQuery({
    queryKey: queryKeys.runtimeAssets.residentAgents(),
    queryFn: listResidentAgents,
    staleTime: Infinity,
    enabled: Boolean(onSubmit),
  });
  const instructionAgents = (residentAgentsQuery.data ?? []).filter((item) => item.capabilities.instructions);
  const agentOptions = instructionAgents.map((item) => ({ value: item.id, label: item.displayName }));
  if (!onSubmit) {
    return (
      <Dialog title={value.name} onDismiss={onClose} wide>
        <div className="stack">
          <div className="row">
            <span className="chip">{mcpAgentLabels[value.agent]}</span>
            <span className="muted small">用户 AGENTS.md</span>
          </div>
          <pre className="code-block">{value.content}</pre>
          <ErrorBanner error={error} />
        </div>
      </Dialog>
    );
  }
  const fields = (
    <>
      <div className="env-two-col">
        <label className="form-field">
          <span>平台显示名</span>
          <input required maxLength={256} value={value.name} disabled={busy} onChange={(event) => onChange?.({ ...value, name: event.target.value })} />
        </label>
        <div className="form-field">
          <span className="field-label">适用 Agent</span>
          <SelectMenu
            ariaLabel="适用 Agent"
            value={value.agent}
            disabled={busy}
            options={agentOptions}
            onChange={(agent) => {
              const found = instructionAgents.find((item) => item.id === agent);
              if (found) onChange?.({ ...value, agent: found.id });
            }}
          />
        </div>
      </div>
      <label className="form-field">
        <span>AGENTS.md</span>
        <textarea aria-label="AGENTS.md" className="mono" rows={16} value={value.content} disabled={busy} onChange={(event) => onChange?.({ ...value, content: event.target.value })} />
      </label>
      <ErrorBanner error={error ?? residentAgentsQuery.error} />
      <div className="dialog-actions">
        <button type="button" className="btn" disabled={busy} onClick={onClose}>取消</button>
        <button
          type="submit"
          className="btn btn-primary"
          disabled={busy || !value.name.trim() || !instructionAgents.some((item) => item.id === value.agent)}
        >
          {busy ? '保存中…' : '保存'}
        </button>
      </div>
    </>
  );
  return (
    <Dialog title={value.id ? '编辑用户指令' : '新建用户指令'} onDismiss={onClose} dismissDisabled={busy} wide>
      <form className="stack" onSubmit={onSubmit}>{fields}</form>
    </Dialog>
  );
}

function Values({ label, value, onChange }: { label: string; value: ValuePair[]; onChange?: (value: ValuePair[]) => void }) {
  if (!onChange && !value.length) return null;
  return (
    <div className="form-field">
      <div className="section-head">
        <span className="field-label">{label}</span>
        {onChange ? (
          <button type="button" className="btn btn-ghost btn-small" onClick={() => onChange([...value, { key: '', value: '' }])}>
            <Icon name="plus" size={14} /> 添加{label}
          </button>
        ) : null}
      </div>
      {value.map((pair, index) => (
        <div className="row" style={{ alignItems: 'center', flexWrap: 'nowrap' }} key={index}>
          <div className="env-two-col" style={{ flex: 1 }}>
            <input
              required
              className="input mono"
              aria-label={`${label}名称 ${index + 1}`}
              value={pair.key}
              autoComplete="off"
              readOnly={!onChange}
              onChange={(event) => onChange?.(value.map((entry, i) => i === index ? { ...entry, key: event.target.value } : entry))}
            />
            <input
              type="password"
              className="input"
              aria-label={`${label}值 ${index + 1}`}
              value={pair.value}
              autoComplete="new-password"
              readOnly={!onChange}
              onChange={(event) => onChange?.(value.map((entry, i) => i === index ? { ...entry, value: event.target.value } : entry))}
            />
          </div>
          {onChange ? (
            <button
              type="button"
              className="btn btn-danger-ghost btn-icon-only btn-small"
              aria-label={`删除${label} ${index + 1}`}
              title={`删除${label} ${index + 1}`}
              onClick={() => onChange(value.filter((_, i) => i !== index))}
            >
              <Icon name="trash" size={14} />
            </button>
          ) : null}
        </div>
      ))}
    </div>
  );
}

export function MCPSourceDialog({ source, env, headers, onChange, onEnvChange, onHeadersChange, onSubmit, onClose, busy = false, error }: {
  source: MCPSource;
  env?: ValuePair[];
  headers?: ValuePair[];
  onChange?: (value: MCPSource) => void;
  onEnvChange?: (value: ValuePair[]) => void;
  onHeadersChange?: (value: ValuePair[]) => void;
  onSubmit?: (event: FormEvent<HTMLFormElement>) => void;
  onClose: () => void;
  busy?: boolean;
  error?: unknown;
}) {
  const readOnly = !onSubmit;
  const fields = (
    <>
      <fieldset className="stack" disabled={busy} style={{ border: 0, margin: 0, padding: 0 }}>
        <div className="env-two-col">
          <label className="form-field">
            <span>名称</span>
            <input required maxLength={256} value={source.name} readOnly={readOnly} onChange={(event) => onChange?.({ ...source, name: event.target.value })} />
          </label>
          <div className="form-field">
            <span className="field-label">连接方式</span>
            <SelectMenu
              ariaLabel="MCP 连接方式"
              value={source.transport}
              disabled={busy || readOnly}
              options={[{ value: 'stdio', label: 'stdio' }, { value: 'http', label: 'Streamable HTTP' }]}
              onChange={(transport) => { if (transport === 'stdio' || transport === 'http') onChange?.({ ...source, transport }); }}
            />
          </div>
        </div>
        <ToggleSwitch label="启用" checked={source.enabled} disabled={busy || readOnly} onCheckedChange={(enabled) => onChange?.({ ...source, enabled })} />
        {source.transport === 'stdio' ? (
          <>
            <label className="form-field">
              <span>命令</span>
              <input required className="mono" value={source.command ?? ''} autoComplete="off" readOnly={readOnly} onChange={(event) => onChange?.({ ...source, command: event.target.value })} />
            </label>
            {!readOnly || source.args?.length ? (
              <div className="form-field">
                <div className="section-head">
                  <span className="field-label">参数</span>
                  {!readOnly ? (
                    <button type="button" className="btn btn-ghost btn-small" onClick={() => onChange?.({ ...source, args: [...(source.args ?? []), ''] })}>
                      <Icon name="plus" size={14} /> 添加参数
                    </button>
                  ) : null}
                </div>
                {source.args?.map((arg, index) => (
                  <div className="row" style={{ alignItems: 'center', flexWrap: 'nowrap' }} key={index}>
                    <input
                      className="input mono"
                      style={{ flex: 1 }}
                      aria-label={`参数 ${index + 1}`}
                      value={arg}
                      readOnly={readOnly}
                      onChange={(event) => onChange?.({ ...source, args: source.args?.map((item, i) => i === index ? event.target.value : item) })}
                    />
                    {!readOnly ? (
                      <button
                        type="button"
                        className="btn btn-danger-ghost btn-icon-only btn-small"
                        aria-label={`删除参数 ${index + 1}`}
                        title={`删除参数 ${index + 1}`}
                        onClick={() => onChange?.({ ...source, args: source.args?.filter((_, i) => i !== index) })}
                      >
                        <Icon name="trash" size={14} />
                      </button>
                    ) : null}
                  </div>
                ))}
              </div>
            ) : null}
            <Values label="环境变量" value={env ?? Object.entries(source.env ?? {}).map(([key, value]) => ({ key, value }))} onChange={onEnvChange} />
            {!readOnly || source.cwd ? (
              <Disclosure variant="inline" title="可选设置" defaultOpen={readOnly}>
                <label className="form-field">
                  <span>工作目录</span>
                  <input className="mono" value={source.cwd ?? ''} autoComplete="off" readOnly={readOnly} onChange={(event) => onChange?.({ ...source, cwd: event.target.value })} />
                </label>
              </Disclosure>
            ) : null}
          </>
        ) : (
          <>
            <label className="form-field">
              <span>URL</span>
              <input type="url" required className="mono" value={source.url ?? ''} autoComplete="off" readOnly={readOnly} onChange={(event) => onChange?.({ ...source, url: event.target.value })} />
            </label>
            <Values label="请求头" value={headers ?? Object.entries(source.headers ?? {}).map(([key, value]) => ({ key, value }))} onChange={onHeadersChange} />
          </>
        )}
      </fieldset>
      <ErrorBanner error={error} />
      {!readOnly ? (
        <div className="dialog-actions">
          <button type="button" className="btn" disabled={busy} onClick={onClose}>取消</button>
          <button type="submit" className="btn btn-primary" disabled={busy || !source.name.trim()}>{busy ? '保存中…' : '保存'}</button>
        </div>
      ) : null}
    </>
  );
  return (
    <Dialog title={readOnly ? source.name : source.id ? '编辑 MCP' : '新建 MCP'} onDismiss={onClose} dismissDisabled={busy} wide>
      {onSubmit ? <form className="stack" onSubmit={onSubmit}>{fields}</form> : <div className="stack">{fields}</div>}
    </Dialog>
  );
}

export function PluginDetailDialog({ source, plugin, onClose, busy = false, error, actions }: {
  source: PluginSource;
  plugin: PluginEntry;
  onClose: () => void;
  busy?: boolean;
  error?: unknown;
  actions?: ReactNode;
}) {
  return (
    <Dialog title={plugin.name} onDismiss={onClose} dismissDisabled={busy}>
      <div className="stack">
        <div className="row">
          <span className="chip">{source.agent === 'codex' ? 'Codex' : 'OMP'}</span>
        </div>
        {plugin.description ? <p className="muted">{plugin.description}</p> : null}
        <div className="kv-grid">
          <Field label="库快照版本">{plugin.version || '—'}</Field>
          <Field label="来源">{source.name}</Field>
          <Field label="更新时间">{new Date(source.updatedAt).toLocaleString()}</Field>
          {plugin.id !== plugin.name ? (
            <div style={{ gridColumn: '1 / -1' }}>
              <Field label="Plugin ID"><span className="mono">{plugin.id}</span></Field>
            </div>
          ) : null}
          <div style={{ gridColumn: '1 / -1' }}>
            <Field label="目录传输"><span className="mono">{source.kind ?? 'git'} · {source.url}</span></Field>
          </div>
          {plugin.source ? (
            <div style={{ gridColumn: '1 / -1' }}>
              <Field label="插件本体来源">
                <pre className="code-block" style={{ width: '100%' }}>{JSON.stringify(plugin.source, null, 2)}</pre>
              </Field>
            </div>
          ) : null}
          {source.commit ? (
            <div style={{ gridColumn: '1 / -1' }}>
              <Field label="发现时 Commit"><span className="mono">{source.commit}</span></Field>
            </div>
          ) : null}
        </div>
        <ErrorBanner error={error} />
        {actions ? <div className="dialog-actions">{actions}</div> : null}
      </div>
    </Dialog>
  );
}
