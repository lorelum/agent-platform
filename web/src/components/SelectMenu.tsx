import type { ReactNode } from 'react';
import { Select } from '@base-ui/react/select';
import { Combobox } from '@base-ui/react/combobox';
import { Icon } from './Icon';
import type { IconName } from './Icon';

export type SelectOption = {
  value: string;
  label: ReactNode;
  triggerLabel?: string;
  searchText?: string;
  note?: ReactNode;
  disabled?: boolean;
};

export function SelectMenu({
  value,
  options,
  onChange,
  placeholder = '请选择',
  ariaLabel,
  className = '',
  popupClassName = '',
  searchable = false,
  searchPlaceholder = '搜索…',
  emptyText = '无匹配项',
  disabled = false,
  icon,
}: {
  value: string;
  options: SelectOption[];
  onChange: (value: string) => void;
  placeholder?: string;
  ariaLabel: string;
  className?: string;
  popupClassName?: string;
  searchable?: boolean;
  searchPlaceholder?: string;
  emptyText?: string;
  disabled?: boolean;
  icon?: IconName;
}) {
  const selected = options.find((option) => option.value === value);
  const text = (option: SelectOption) =>
    option.triggerLabel ?? (typeof option.label === 'string' ? option.label : option.value);

  if (searchable) {
    return (
      <Combobox.Root
        items={options}
        value={selected ?? null}
        disabled={disabled}
        itemToStringLabel={text}
        filter={(item, query) =>
          (item.searchText ?? text(item)).toLocaleLowerCase().includes(query.trim().toLocaleLowerCase())
        }
        isItemEqualToValue={(a, b) => a.value === b.value}
        onValueChange={(option) => {
          if (option && !option.disabled) onChange(option.value);
        }}
      >
        <Combobox.Trigger className={`select-trigger ${className}`.trim()} aria-label={ariaLabel}>
          <span className="select-value">
            {icon ? <Icon name={icon} size={15} /> : null}
            <span>{selected ? text(selected) : placeholder}</span>
          </span>
          <Icon name="chevron-down" size={13} />
        </Combobox.Trigger>
        <Combobox.Portal>
          <Combobox.Positioner sideOffset={6} className="picker-positioner">
            <Combobox.Popup className={`picker-popup ${popupClassName}`.trim()}>
              <Combobox.Input
                className="picker-search"
                placeholder={searchPlaceholder}
                aria-label={`搜索${ariaLabel}`}
              />
              <Combobox.Empty className="picker-empty">{emptyText}</Combobox.Empty>
              <Combobox.List>
                {(option: SelectOption) => (
                  <Combobox.Item
                    key={option.value}
                    value={option}
                    disabled={option.disabled}
                    className="picker-option"
                  >
                    <span>{option.label}</span>
                    {option.note ? <small>{option.note}</small> : null}
                    <Combobox.ItemIndicator className="picker-check">
                      <Icon name="check" size={14} />
                    </Combobox.ItemIndicator>
                  </Combobox.Item>
                )}
              </Combobox.List>
            </Combobox.Popup>
          </Combobox.Positioner>
        </Combobox.Portal>
      </Combobox.Root>
    );
  }

  return (
    <Select.Root
      value={value}
      onValueChange={(next) => {
        if (next !== null) onChange(next);
      }}
      items={options}
      disabled={disabled}
    >
      <Select.Trigger className={`select-trigger ${className}`.trim()} aria-label={ariaLabel}>
        <span className="select-value">
          {icon ? <Icon name={icon} size={15} /> : null}
          <span>{selected ? text(selected) : placeholder}</span>
        </span>
        <Select.Icon className="select-chevron">
          <Icon name="chevron-down" size={13} />
        </Select.Icon>
      </Select.Trigger>
      <Select.Portal>
        <Select.Positioner sideOffset={6} alignItemWithTrigger={false} className="picker-positioner">
          <Select.Popup className={`picker-popup ${popupClassName}`.trim()}>
            <Select.List>
              {options.map((option) => (
                <Select.Item
                  key={option.value}
                  value={option.value}
                  disabled={option.disabled}
                  className="picker-option"
                >
                  <Select.ItemText>{option.label}</Select.ItemText>
                  {option.note ? <small>{option.note}</small> : null}
                  <Select.ItemIndicator className="picker-check">
                    <Icon name="check" size={14} />
                  </Select.ItemIndicator>
                </Select.Item>
              ))}
            </Select.List>
          </Select.Popup>
        </Select.Positioner>
      </Select.Portal>
    </Select.Root>
  );
}
