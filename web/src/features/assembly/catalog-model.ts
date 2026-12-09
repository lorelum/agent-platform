// catalog 面的共享逻辑（#144）：profile.data 的访问器 + codex 模型条目（四字段）
// 的规范化 / 校验。列表计数、模型映射编辑器与激活软校验原先各写一份形状判断，
// 这里收敛为唯一实现。
import { isRecord } from '../../api/client';

/** profile.data.entries（codex 模型条目容器）；非容器形状 → null。 */
export function entriesOf(data: unknown): unknown[] | null {
  if (!isRecord(data) || !Array.isArray(data.entries)) return null;
  return data.entries;
}

export const DEFAULT_CONTEXT_WINDOW = 400000;
export const DEFAULT_REASONING_LEVELS = ['low', 'medium', 'high', 'xhigh'];
export const REASONING_LEVEL_OPTIONS = ['low', 'medium', 'high', 'xhigh', 'max', 'ultra'];
/** 思考等级规范顺序（低→高）：展示与持久化都用它，不受点击先后影响。
 *  含历史档位 none/minimal（旧数据可取消，不再新增）；未知值保持相对次序排在末尾。 */
const REASONING_LEVEL_ORDER = ['none', 'minimal', ...REASONING_LEVEL_OPTIONS];

export function sortReasoningLevels(levels: string[]): string[] {
  const rankOf = (level: string) => {
    const index = REASONING_LEVEL_ORDER.indexOf(level);
    return index === -1 ? REASONING_LEVEL_ORDER.length : index;
  };
  return [...levels].sort((a, b) => rankOf(a) - rankOf(b));
}

/** 上下文窗口解析：支持纯数字与 k/M 单位（400k / 1M / 1.5M），非法返回 null。 */
export function parseContextWindow(text: string): number | null {
  const match = /^(\d+(?:\.\d+)?)([km]?)$/.exec(text.trim().toLowerCase());
  if (match === null) return null;
  const base = Number(match[1]);
  const unit = match[2];
  const value = unit === 'k' ? base * 1000 : unit === 'm' ? base * 1_000_000 : base;
  if (!Number.isFinite(value) || !Number.isInteger(value) || value < 1) return null;
  return value;
}

/** 上下文窗口展示：能整除就用紧凑单位（400000 → 400k、1000000 → 1M），否则原样。 */
export function formatContextWindow(text: string): string {
  const value = parseContextWindow(text);
  if (value === null) return text;
  if (value % 1_000_000 === 0) return `${value / 1_000_000}M`;
  if (value % 1000 === 0) return `${value / 1000}k`;
  return String(value);
}

export type ModelEntryRow = {
  key: string;
  displayName: string;
  model: string;
  contextWindow: string;
  supportsImages: boolean;
  reasoningLevels: string[];
  defaultReasoning: string;
};

let nextModelRowKey = 0;

export function newModelEntryRow(seed: Partial<Omit<ModelEntryRow, 'key'>> = {}): ModelEntryRow {
  nextModelRowKey += 1;
  return {
    key: `model-row-${nextModelRowKey}`,
    displayName: seed.displayName ?? '',
    model: seed.model ?? '',
    contextWindow: formatContextWindow(seed.contextWindow ?? String(DEFAULT_CONTEXT_WINDOW)),
    supportsImages: seed.supportsImages ?? false,
    reasoningLevels: sortReasoningLevels(seed.reasoningLevels ?? [...DEFAULT_REASONING_LEVELS]),
    defaultReasoning: seed.defaultReasoning ?? 'high',
  };
}

/** data.entries → 编辑行；形状不符的条目给一行空白，不静默丢弃。 */
export function modelRowsFromData(data: unknown): ModelEntryRow[] | null {
  const entries = entriesOf(data);
  if (entries === null) return null;
  return entries.map((entry) => {
    if (!isRecord(entry)) return newModelEntryRow();
    const reasoningLevels = Array.isArray(entry.reasoningLevels)
      ? entry.reasoningLevels.filter((value): value is string => typeof value === 'string' && value !== '')
      : [...DEFAULT_REASONING_LEVELS];
    const defaultReasoning =
      typeof entry.defaultReasoning === 'string' && reasoningLevels.includes(entry.defaultReasoning)
        ? entry.defaultReasoning
        : reasoningLevels.includes('high')
          ? 'high'
          : (reasoningLevels[0] ?? '');
    return newModelEntryRow({
      displayName: typeof entry.displayName === 'string' ? entry.displayName : '',
      model: typeof entry.model === 'string' ? entry.model : '',
      supportsImages: entry.supportsImages === true,
      contextWindow:
        typeof entry.contextWindow === 'number' ? formatContextWindow(String(entry.contextWindow)) : '',
      reasoningLevels,
      defaultReasoning,
    });
  });
}

export function modelEntryToJSON(row: ModelEntryRow): Record<string, unknown> {
  // 校验（validateModelRows）先行，此处 parse 必成功；进 JSON 前换算回纯数字。
  const entry: Record<string, unknown> = {
    displayName: row.displayName.trim(),
    model: row.model.trim(),
    contextWindow: parseContextWindow(row.contextWindow) ?? 0,
    reasoningLevels: row.reasoningLevels,
  };
  if (row.supportsImages) entry.supportsImages = true;
  if (row.defaultReasoning !== '') entry.defaultReasoning = row.defaultReasoning;
  return entry;
}

export function rowsToData(rows: ModelEntryRow[]): Record<string, unknown> {
  return { entries: rows.map(modelEntryToJSON) };
}

export function validateModelRows(rows: ModelEntryRow[]): {
  data: Record<string, unknown> | null;
  error: string | null;
} {
  if (rows.length === 0) return { data: null, error: '至少保留一个模型条目。' };
  for (const [index, row] of rows.entries()) {
    const number = index + 1;
    if (row.displayName.trim() === '') return { data: null, error: `第 ${number} 行的菜单显示名不能为空。` };
    if (row.model.trim() === '') return { data: null, error: `第 ${number} 行的实际请求模型不能为空。` };
    if (parseContextWindow(row.contextWindow) === null) {
      return { data: null, error: `第 ${number} 行的上下文窗口需为大于 0 的整数或带单位（如 400k / 1M）。` };
    }
    if (row.reasoningLevels.length === 0)
      return { data: null, error: `第 ${number} 行至少选择一个思考等级。` };
    if (row.defaultReasoning !== '' && !row.reasoningLevels.includes(row.defaultReasoning)) {
      return { data: null, error: `第 ${number} 行的默认思考等级必须包含在思考等级列表中。` };
    }
  }
  return { data: rowsToData(rows), error: null };
}
