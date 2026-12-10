import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Dialog, ErrorBanner, Icon, Loading, SelectMenu } from '../../shared/ui';
import { catalog, type Profile } from './api';
import { capabilityKinds, type Capability } from './capability-kinds';

export type Selections = Required<Pick<Profile, 'nativeTools' | 'tools' | 'toolPolicies' | 'skills' | 'mcpTools'>>;
type Kind = Capability['kind'];

function toggleCapability(selected: Selections, cap: Capability, checked: boolean): Selections {
  const toggle = (items: string[]) => checked ? [...items, cap.name] : items.filter(item => item !== cap.name);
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
    const mcpTools = checked ? [...selected.mcpTools, { sourceId: cap.sourceId, toolName: cap.name, policy: cap.policy }]
      : selected.mcpTools.filter(tool => tool.sourceId !== cap.sourceId || tool.toolName !== cap.name);
    return { ...selected, mcpTools };
  }
  return selected;
}

function isSelected(selected: Selections, cap: Capability): boolean {
  switch (cap.kind) {
    case 'nativeTool': return selected.nativeTools.includes(cap.name);
    case 'tool': return selected.tools.includes(cap.name);
    case 'skill': return Object.prototype.hasOwnProperty.call(selected.skills, cap.name);
    case 'mcp': return selected.mcpTools.some(tool => tool.sourceId === cap.sourceId && tool.toolName === cap.name);
  }
}
type Policy = NonNullable<Capability['policy']>;
const policies = ['allow', 'ask', 'deny'] as const;
const policyOptions = policies.map(value => ({ value, label: value }));

type PolicyChange = (name: string, sourceId: string | undefined, policy: Policy) => void;

function PolicyLabel({ policy, subject, onChange }: { policy?: Policy; subject?: string; onChange?: (policy: Policy) => void }) {
  if (!policy) return null;
  if (!onChange) return <span className="cap-policy" data-policy={policy}>{policy}</span>;
  return <SelectMenu value={policy} options={policyOptions} ariaLabel={`${subject} 执行策略`}
    className="policy-trigger" popupClassName="policy-popup" onChange={value => {
      const next = policies.find(item => item === value);
      if (next) onChange(next);
    }} />;
}

export function SelectionSummary({ value, onPolicyChange }: { value: Partial<Selections>; onPolicyChange?: PolicyChange }) {
  const entries: Record<Kind, { name: string; policy?: Policy; sourceId?: string }[]> = {
    skill: Object.keys(value.skills ?? {}).map(name => ({ name })),
    tool: (value.tools ?? []).map(name => ({ name, policy: value.toolPolicies?.[name] })),
    nativeTool: (value.nativeTools ?? []).map(name => ({ name })),
    mcp: (value.mcpTools ?? []).map(t => ({ name: t.toolName, sourceId: t.sourceId, policy: t.policy })),
  };
  const selected = capabilityKinds.filter(({ kind }) => entries[kind].length);
  return selected.length ? <dl className="profile-selection-summary">{selected.map(({ kind, label, icon }) =>
    <div key={kind}><dt><Icon name={icon} size={16} />{label}</dt>
      <dd>{entries[kind].map(({ name, policy, sourceId }) => <span className="cap-chip" key={`${sourceId ?? ''}:${name}`}>
        <span className="cap-chip-face">{name}<PolicyLabel policy={policy} subject={sourceId ? `${sourceId} / ${name}` : name}
          onChange={onPolicyChange && (next => onPolicyChange(name, sourceId, next))} /></span>
      </span>)}</dd></div>
  )}</dl> : <p className="muted profile-empty">尚未选择能力</p>;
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
  const kinds = capabilityKinds.filter(({ kind }) => caps.some(cap => cap.kind === kind));
  const group = category ?? capabilityKinds.find(({ kind }) => caps.some(cap => cap.kind === kind && isSelected(initial, cap)))?.kind
    ?? kinds[0]?.kind;
  const available = caps.filter(cap => cap.kind === group);
  const visible = needle ? available.filter(cap => `${cap.name} ${cap.sourceId ?? ''}`.toLowerCase().includes(needle)) : available;
  const selectedCount = caps.reduce((count, cap) => count + Number(chosen(cap)), 0);
  function displayedPolicy(cap: Capability) {
    if (!chosen(cap) || !isSelected(initial, cap)) return cap.policy;
    if (cap.kind === 'tool') return initial.toolPolicies[cap.name];
    if (cap.kind === 'mcp') return initial.mcpTools.find(t => t.sourceId === cap.sourceId && t.toolName === cap.name)?.policy;
  }
  function toggle(cap: Capability) {
    setChanges(previous => {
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
  return <Dialog title="选择能力" wide className="profile-picker" onDismiss={onClose}>
    <nav className="picker-categories" aria-label="能力分类">{kinds.map(({ kind, label }) =>
      <button type="button" key={kind} aria-pressed={group === kind} onClick={() => { setCategory(kind); setQuery(''); }}>{label}</button>
    )}</nav>
    <div className="picker-stage">
      {group !== 'nativeTool' && available.length > 8 && <label className="picker-search"><Icon name="search" size={15} /><input type="search" aria-label="搜索当前分类" placeholder={group === 'mcp' ? '搜索名称或 MCP 来源' : '搜索名称'} value={query} onChange={e => setQuery(e.target.value)} /></label>}
      <ErrorBanner error={inventory.error} />{inventory.isPending && <Loading />}
      {inventory.isError && <button type="button" className="btn" onClick={() => void inventory.refetch()}>重试</button>}
      {inventory.isSuccess && !visible.length && <p className="muted">{needle ? '没有匹配的能力' : '此分类暂无可选能力'}</p>}
      {!!visible.length && <div className="picker-options" role="group" aria-label="可选能力">{visible.map(cap =>
        <button type="button" key={keyOf(cap)} className="cap-option" aria-label={cap.sourceId ? `${cap.name} · ${cap.sourceId}` : cap.name} aria-pressed={chosen(cap)} onClick={() => toggle(cap)}>
          <span className="cap-chip-face"><strong>{cap.name}</strong><PolicyLabel policy={displayedPolicy(cap)} /></span>
          <Icon name={chosen(cap) ? 'check' : 'plus'} size={14} />
        </button>
      )}</div>}
    </div><footer className="picker-footer"><span role="status">已选 <b>{selectedCount}</b> 项</span><div className="row">
      <button type="button" className="btn btn-ghost" onClick={onClose}>取消</button><button type="button" className="btn btn-primary" disabled={!changes.size} onClick={apply}>应用选择</button>
    </div></footer>
  </Dialog>;
}
