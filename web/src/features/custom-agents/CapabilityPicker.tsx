import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { ErrorBanner } from '@/components/Feedback';
import { SearchInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Loading } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { catalog, type Profile } from './api';
import { capabilityKinds, type Capability } from './capability-kinds';

export type Selections = Required<Pick<Profile, 'nativeTools' | 'tools' | 'toolPolicies' | 'skills' | 'mcpTools'>>;
type Kind = Capability['kind'];

function toggleCapability(selected: Selections, cap: Capability, checked: boolean): Selections {
  const toggle = (items: string[]) => checked ? [...items, cap.name] : items.filter((item) => item !== cap.name);
  if (cap.kind === 'nativeTool') return { ...selected, nativeTools: toggle(selected.nativeTools) };
  if (cap.kind === 'skill') {
    const skills = { ...selected.skills };
    if (checked) skills[cap.name] = '';
    else delete skills[cap.name];
    return { ...selected, skills };
  }
  if (cap.kind === 'tool' && cap.policy) {
    const toolPolicies = { ...selected.toolPolicies };
    if (checked) toolPolicies[cap.name] = cap.policy;
    else delete toolPolicies[cap.name];
    return { ...selected, tools: toggle(selected.tools), toolPolicies };
  }
  if (cap.kind === 'mcp' && cap.sourceId && cap.policy) {
    const mcpTools = checked
      ? [...selected.mcpTools, { sourceId: cap.sourceId, toolName: cap.name, policy: cap.policy }]
      : selected.mcpTools.filter((tool) => tool.sourceId !== cap.sourceId || tool.toolName !== cap.name);
    return { ...selected, mcpTools };
  }
  return selected;
}

function isSelected(selected: Selections, cap: Capability): boolean {
  switch (cap.kind) {
    case 'nativeTool': return selected.nativeTools.includes(cap.name);
    case 'tool': return selected.tools.includes(cap.name);
    case 'skill': return Object.prototype.hasOwnProperty.call(selected.skills, cap.name);
    case 'mcp': return selected.mcpTools.some((tool) => tool.sourceId === cap.sourceId && tool.toolName === cap.name);
  }
}

type Policy = NonNullable<Capability['policy']>;
const policies = ['allow', 'ask', 'deny'] as const;
const policyOptions = policies.map((value) => ({ value, label: value }));

type PolicyChange = (name: string, sourceId: string | undefined, policy: Policy) => void;
type CapabilityRemove = (kind: Kind, name: string, sourceId?: string) => void;

function PolicyLabel({ policy, subject, onChange }: { policy?: Policy; subject?: string; onChange?: (policy: Policy) => void }) {
  if (!policy) return null;
  const tone = policy === 'allow' ? 'ok' : policy === 'deny' ? 'error' : 'warn';
  if (!onChange) {
    return (
      <span className={`badge badge-${tone}`} style={{ height: 20, padding: '0 7px' }} data-policy={policy}>
        {policy}
      </span>
    );
  }
  return (
    <SelectMenu
      value={policy}
      options={policyOptions}
      ariaLabel={`${subject} 执行策略`}
      className={`select-trigger-compact policy-select-${tone}`}
      popupClassName="picker-popup-compact"
      onChange={(value) => {
        const next = policies.find((item) => item === value);
        if (next) onChange(next);
      }}
    />
  );
}

export function SelectionSummary({ value, onPolicyChange, onRemove }: {
  value: Partial<Selections>; onPolicyChange?: PolicyChange; onRemove?: CapabilityRemove;
}) {
  const entries: Record<Kind, { name: string; policy?: Policy; sourceId?: string }[]> = {
    skill: Object.keys(value.skills ?? {}).map((name) => ({ name })),
    tool: (value.tools ?? []).map((name) => ({ name, policy: value.toolPolicies?.[name] })),
    nativeTool: (value.nativeTools ?? []).map((name) => ({ name })),
    mcp: (value.mcpTools ?? []).map((t) => ({ name: t.toolName, sourceId: t.sourceId, policy: t.policy })),
  };
  const selected = capabilityKinds.filter(({ kind }) => entries[kind].length);
  return selected.length ? (
    <dl className="stack">
      {selected.map(({ kind, label, icon }) => (
        <div className="stack-sm" key={kind}>
          <dt className="row small" style={{ fontWeight: 'var(--weight-medium)', color: 'var(--ink-secondary)' }}>
            <Icon name={icon} size={15} />
            <span>{label}</span>
            <span className="muted" style={{ fontSize: 11.5 }}>{entries[kind].length}</span>
          </dt>
          <dd className="cap-chip-grid">
            {entries[kind].map(({ name, policy, sourceId }) => {
              const subject = sourceId ? `${sourceId} / ${name}` : name;
              return (
                <span
                  className="chip"
                  style={{ height: 'auto', minHeight: 28, padding: (onPolicyChange && policy) || onRemove ? '3px 6px 3px 10px' : '4px 10px' }}
                  key={`${sourceId ?? ''}:${name}`}
                  title={sourceId ? subject : undefined}
                >
                  <span>{name}</span>
                  <PolicyLabel
                    policy={policy}
                    subject={subject}
                    onChange={onPolicyChange && ((next) => onPolicyChange(name, sourceId, next))}
                  />
                  {onRemove ? (
                    <button
                      type="button"
                      className="btn-icon"
                      style={{ width: 20, height: 20, padding: 0 }}
                      aria-label={`移除 ${subject}`}
                      onClick={() => onRemove(kind, name, sourceId)}
                    >
                      <Icon name="x" size={12} />
                    </button>
                  ) : null}
                </span>
              );
            })}
          </dd>
        </div>
      ))}
    </dl>
  ) : (
    <p className="muted small">尚未选择能力</p>
  );
}

export function CapabilityPicker({ initial, onApply, onClose }: {
  initial: Selections; onApply: (selection: Selections) => void; onClose: () => void;
}) {
  const inventory = useQuery(catalog());
  const [query, setQuery] = useState('');
  const [category, setCategory] = useState<Kind>();
  const [changes, setChanges] = useState(new Map<string, Capability>());
  const caps = inventory.data?.capabilities ?? [];
  const keyOf = (cap: Capability) => `${cap.kind}:${cap.sourceId ?? ''}:${cap.name}`;
  const chosen = (cap: Capability) => isSelected(initial, cap) !== changes.has(keyOf(cap));
  const needle = query.trim().toLowerCase();
  const kinds = capabilityKinds.filter(({ kind }) => caps.some((cap) => cap.kind === kind));
  const group = category ?? capabilityKinds.find(({ kind }) => caps.some((cap) => cap.kind === kind && isSelected(initial, cap)))?.kind
    ?? kinds[0]?.kind;
  const available = caps.filter((cap) => cap.kind === group);
  const visible = needle ? available.filter((cap) => `${cap.name} ${cap.sourceId ?? ''}`.toLowerCase().includes(needle)) : available;
  const selectedCount = caps.reduce((count, cap) => count + Number(chosen(cap)), 0);

  function displayedPolicy(cap: Capability) {
    if (!chosen(cap) || !isSelected(initial, cap)) return cap.policy;
    if (cap.kind === 'tool') return initial.toolPolicies[cap.name];
    if (cap.kind === 'mcp') return initial.mcpTools.find((t) => t.sourceId === cap.sourceId && t.toolName === cap.name)?.policy;
  }

  function toggle(cap: Capability) {
    setChanges((previous) => {
      const next = new Map(previous);
      if (!next.delete(keyOf(cap))) next.set(keyOf(cap), cap);
      return next;
    });
  }

  function apply() {
    let selection = initial;
    for (const cap of changes.values()) selection = toggleCapability(selection, cap, !isSelected(initial, cap));
    onApply(selection);
  }

  return (
    <Dialog title="选择能力" wide onDismiss={onClose}>
      <nav className="segmented-control" aria-label="能力分类">
        {kinds.map(({ kind, label }) => (
          <button
            type="button"
            key={kind}
            className={group === kind ? 'active' : undefined}
            aria-pressed={group === kind}
            onClick={() => { setCategory(kind); setQuery(''); }}
          >
            {label}
          </button>
        ))}
      </nav>
      <div className="stack" style={{ minHeight: 220 }}>
        {group !== 'nativeTool' && available.length > 8 ? (
          <SearchInput
            value={query}
            onChange={setQuery}
            ariaLabel="搜索当前分类"
            placeholder={group === 'mcp' ? '搜索名称或 MCP 来源' : '搜索名称'}
          />
        ) : null}
        <ErrorBanner error={inventory.error} />
        {inventory.isPending ? <Loading /> : null}
        {inventory.isError ? (
          <div>
            <button type="button" className="btn" onClick={() => void inventory.refetch()}>重试</button>
          </div>
        ) : null}
        {inventory.isSuccess && !visible.length ? (
          <p className="muted small">{needle ? '没有匹配的能力' : '此分类暂无可选能力'}</p>
        ) : null}
        {visible.length ? (
          <div className="agent-option-grid" role="group" aria-label="可选能力">
            {visible.map((cap) => (
              <button
                type="button"
                key={keyOf(cap)}
                className="selection-card cap-option"
                style={{ alignItems: 'center', justifyContent: 'space-between', width: '100%' }}
                aria-label={cap.sourceId ? `${cap.name} · ${cap.sourceId}` : cap.name}
                aria-pressed={chosen(cap)}
                onClick={() => toggle(cap)}
              >
                <span className="row" style={{ minWidth: 0 }}>
                  <strong>{cap.name}</strong>
                  <PolicyLabel policy={displayedPolicy(cap)} />
                </span>
                <Icon name={chosen(cap) ? 'check' : 'plus'} size={14} />
              </button>
            ))}
          </div>
        ) : null}
      </div>
      <footer className="dialog-actions" style={{ justifyContent: 'space-between' }}>
        <span className="muted small" role="status">已选 <strong>{selectedCount}</strong> 项</span>
        <div className="row">
          <button type="button" className="btn" onClick={onClose}>取消</button>
          <button type="button" className="btn btn-primary" disabled={!changes.size} onClick={apply}>应用选择</button>
        </div>
      </footer>
    </Dialog>
  );
}
