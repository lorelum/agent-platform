// catalog 面的共享访问器（#144）。profile.data 是联合类型：codex 为
// `{ entries: [...] }` 容器，其它 framework 为任意对象——形状规则原先在列表
// 计数 / 模型映射编辑器 / 激活软校验三处各写一份，这里收敛为唯一实现。
import { isRecord } from './api/client';

/** profile.data.entries（codex 模型条目容器）；非容器形状 → null。 */
export function entriesOf(data: unknown): unknown[] | null {
  if (!isRecord(data) || !Array.isArray(data.entries)) return null;
  return data.entries;
}
