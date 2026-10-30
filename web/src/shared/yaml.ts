import type { Document } from 'yaml';
import { isMap, parseDocument } from 'yaml';

export type ParsedYaml = { doc: Document.Parsed; error: null } | { doc: null; error: string };

export function parseYaml(text: string): ParsedYaml {
  try {
    const doc = parseDocument(text);
    if (doc.errors.length > 0) return { doc: null, error: doc.errors[0].message };
    if (doc.contents === null || !isMap(doc.contents)) {
      return { doc: null, error: '顶层必须是键值映射（YAML map）。' };
    }
    return { doc, error: null };
  } catch (err) {
    return { doc: null, error: err instanceof Error ? err.message : String(err) };
  }
}
