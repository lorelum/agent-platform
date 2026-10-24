// OMP 双 YAML 编辑的 Document 层：所有表单修改都落在同一个 YAML Document 上，
// 只改目标节点，保留注释、键顺序与未知字段（issue #321）。
//
// 解析纪律：原文非法时返回 doc=null，调用方据此禁用表单与保存；不保留“最后一次
// 合法文档”作为回落，避免用户用旧解析结果覆盖当前非法原文。
import { isMap, isScalar, isSeq, parseDocument, type Document } from 'yaml';

export type YamlPath = Array<string | number>;

export type ParsedYaml = { doc: Document.Parsed; error: null } | { doc: null; error: string };

/** 解析 YAML 原文；成功才产出可变更的 Document，失败只给错误。 */
export function parseYaml(text: string): ParsedYaml {
  try {
    const doc = parseDocument(text);
    if (doc.errors.length > 0) return { doc: null, error: doc.errors[0].message };
    if (doc.contents !== null && !isMap(doc.contents)) {
      return { doc: null, error: '顶层必须是键值映射（YAML map）。' };
    }
    return { doc, error: null };
  } catch (err) {
    return { doc: null, error: err instanceof Error ? err.message : String(err) };
  }
}

/** 表单改完节点后的文本（不折行，避免重排长值）。 */
export function yamlText(doc: Document.Parsed): string {
  return doc.toString({ lineWidth: 0 });
}

export function recordKeys(doc: Document.Parsed, path: YamlPath): string[] {
  const node = doc.getIn(path);
  return isMap(node) ? node.items.map((pair) => String(pair.key)) : [];
}

export function getString(doc: Document.Parsed, path: YamlPath): string | null {
  const node = doc.getIn(path, true);
  if (isScalar(node) && node.value != null) return String(node.value);
  return null;
}

export function getBoolean(doc: Document.Parsed, path: YamlPath): boolean | null {
  const node = doc.getIn(path, true);
  return isScalar(node) && typeof node.value === 'boolean' ? node.value : null;
}

export function getNumber(doc: Document.Parsed, path: YamlPath): number | null {
  const node = doc.getIn(path, true);
  return isScalar(node) && typeof node.value === 'number' && Number.isFinite(node.value) ? node.value : null;
}

/** 角色值可能是单标量、逗号分隔或序列；统一转成展示文本。 */
export function nodeToSelectorText(node: unknown): string {
  if (isScalar(node)) return node.value == null ? '' : String(node.value);
  if (isSeq(node)) return node.items.map((item) => nodeToSelectorText(item)).filter((item) => item !== '').join(', ');
  return '';
}

export function getStringList(doc: Document.Parsed, path: YamlPath): string[] {
  const node = doc.getIn(path);
  if (isSeq(node)) {
    return node.items
      .map((item) => nodeToSelectorText(item))
      .filter((item) => item !== '');
  }
  const scalar = getString(doc, path);
  if (scalar === null) return [];
  // enabledModels 还可以是路径作用域对象；只把纯字符串项当作显式名单。
  return scalar === '' ? [] : [scalar];
}

/** 序列存在时返回长度；路径不是序列（含缺失/标量/映射）返回 null。 */
export function sequenceLength(doc: Document.Parsed, path: YamlPath): number | null {
  const node = doc.getIn(path);
  return isSeq(node) ? node.items.length : null;
}

/** 删除节点；编辑器多处共用（角色/标签/fallback/模型字段）。 */
export function deleteValue(doc: Document.Parsed, path: YamlPath): void {
  doc.deleteIn(path);
}

/** 追加到序列并保留既有条目节点（含注释）；路径不存在时创建序列。 */
export function appendSequenceItem(doc: Document.Parsed, path: YamlPath, value: unknown): void {
  if (!doc.hasIn(path)) doc.setIn(path, []);
  const node = doc.getIn(path);
  if (!isSeq(node)) return;
  node.items.push(doc.createNode(value));
}

/** 删除序列条目；索引越界时不动。 */
export function removeSequenceItem(doc: Document.Parsed, path: YamlPath, index: number): void {
  const node = doc.getIn(path);
  if (isSeq(node) && index >= 0 && index < node.items.length) node.items.splice(index, 1);
}

/** 移动序列条目（上移/下移），保留条目节点及其注释。 */
export function moveSequenceItem(doc: Document.Parsed, path: YamlPath, from: number, to: number): void {
  const node = doc.getIn(path);
  if (!isSeq(node) || from < 0 || to < 0 || from >= node.items.length || to >= node.items.length || from === to) return;
  const [item] = node.items.splice(from, 1);
  node.items.splice(to, 0, item);
}

/** 追加映射到对象序列（providers.<id>.models），保留既有条目。 */
export function appendMapping(doc: Document.Parsed, path: YamlPath, value: Record<string, unknown>): void {
  if (!doc.hasIn(path)) doc.setIn(path, []);
  const node = doc.getIn(path);
  if (!isSeq(node)) return;
  node.items.push(doc.createNode(value, { flow: false }));
}
