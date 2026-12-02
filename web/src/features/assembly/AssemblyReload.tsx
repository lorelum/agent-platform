import { SelectMenu } from '../../shared/ui';

const options = [
  { value: 'write', label: '仅写入' },
  { value: 'refresh', label: '写入并刷新空闲会话' },
];

export function AssemblyReload({ reload, disabled, onChange }: {
  reload: boolean;
  disabled: boolean;
  onChange: (reload: boolean) => void;
}) {
  return <div className="form-field"><span>应用方式</span><SelectMenu ariaLabel="应用方式" value={reload ? 'refresh' : 'write'} options={options} disabled={disabled} onChange={(value) => onChange(value === 'refresh')} /></div>;
}
export function AssemblyReloadChoice({ reload, clear = false }: { reload: boolean; clear?: boolean }) {
  const action = clear ? '清除' : '写入';
  return <p>{reload ? `${action}并刷新空闲会话。忙碌或待审批的会话可以继续处理。` : `仅${action}。此操作不会请求刷新会话。`}</p>;
}

export function assemblyReloadSummary(status?: string): string {
  if (status === 'completed') return '刷新检查完成，可能没有匹配的会话。';
  if (status === 'partial') return '部分会话已刷新，原因待核实。';
  return '刷新结果未知，请回读核实。';
}
