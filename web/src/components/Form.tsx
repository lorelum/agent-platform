import type { ComponentPropsWithoutRef, ReactNode } from 'react';
import { useState } from 'react';
import { Switch as BaseSwitch } from '@base-ui/react/switch';
import { Icon } from './Icon';

export function FormField({
  label,
  htmlFor,
  action,
  hint,
  error,
  children,
}: {
  label: ReactNode;
  htmlFor?: string;
  action?: ReactNode;
  hint?: ReactNode;
  error?: ReactNode;
  children: ReactNode;
}) {
  return (
    <div className="form-field">
      <div className="form-label-row">
        <label htmlFor={htmlFor}>{label}</label>
        {action}
      </div>
      {children}
      {error ? (
        <span className="form-error" role="alert">
          {error}
        </span>
      ) : hint ? (
        <span className="form-hint">{hint}</span>
      ) : null}
    </div>
  );
}

export function PasswordInput({ disabled, ...props }: Omit<ComponentPropsWithoutRef<'input'>, 'type'>) {
  const [visible, setVisible] = useState(false);
  const label = visible ? '隐藏密码' : '显示密码';
  return (
    <div
      className="password-input"
      onBlur={(event) => {
        if (!event.currentTarget.contains(event.relatedTarget)) setVisible(false);
      }}
    >
      <input {...props} type={visible ? 'text' : 'password'} disabled={disabled} />
      <button
        className="btn btn-ghost btn-icon-only password-input-toggle"
        type="button"
        aria-label={label}
        aria-pressed={visible}
        title={label}
        disabled={disabled}
        onClick={() => setVisible((shown) => !shown)}
      >
        <Icon name={visible ? 'eye-slash' : 'eye'} size={15} />
      </button>
    </div>
  );
}

export function SearchInput({
  value,
  onChange,
  placeholder = '搜索…',
  ariaLabel = '搜索',
  className = '',
}: {
  value: string;
  onChange: (value: string) => void;
  placeholder?: string;
  ariaLabel?: string;
  className?: string;
}) {
  return (
    <label className={`search-field ${className}`.trim()}>
      <Icon name="search" size={15} />
      <input
        type="search"
        value={value}
        onChange={(event) => onChange(event.target.value)}
        placeholder={placeholder}
        aria-label={ariaLabel}
      />
      {value ? (
        <button
          type="button"
          className="btn btn-ghost btn-icon-only btn-small"
          aria-label="清空搜索"
          onClick={() => onChange('')}
          style={{ width: 22, height: 22 }}
        >
          <Icon name="x" size={12} />
        </button>
      ) : null}
    </label>
  );
}

export function SegmentedControl<T extends string>({
  value,
  onChange,
  options,
  ariaLabel,
}: {
  value: T;
  onChange: (value: T) => void;
  options: { value: T; label: ReactNode }[];
  ariaLabel: string;
}) {
  return (
    <div className="segmented-control" role="group" aria-label={ariaLabel}>
      {options.map((opt) => (
        <button
          key={opt.value}
          type="button"
          className={opt.value === value ? 'active' : undefined}
          aria-pressed={opt.value === value}
          onClick={() => onChange(opt.value)}
        >
          {opt.label}
        </button>
      ))}
    </div>
  );
}

export function ToggleSwitch({
  label,
  checked,
  onCheckedChange,
  disabled = false,
}: {
  label: string;
  checked: boolean;
  onCheckedChange: (checked: boolean) => void;
  disabled?: boolean;
}) {
  return (
    <div className="switch-field">
      <span>{label}</span>
      <BaseSwitch.Root
        className="switch-control"
        aria-label={label}
        checked={checked}
        onCheckedChange={onCheckedChange}
        disabled={disabled}
      >
        <BaseSwitch.Thumb className="switch-thumb" />
      </BaseSwitch.Root>
    </div>
  );
}
