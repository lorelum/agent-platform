export function assemblyReloadSummary(status?: string): string {
  if (status === 'completed') return '刷新检查完成，可能没有匹配的会话。';
  if (status === 'partial') return '会话刷新存在失败，结果待核实。';
  return '刷新结果未知，请回读核实。';
}
