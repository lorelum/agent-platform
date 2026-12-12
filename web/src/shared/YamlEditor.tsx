import { useEffect, useRef } from 'react';
import { Annotation, Compartment, EditorState } from '@codemirror/state';
import { EditorView, lineNumbers, highlightActiveLine, keymap } from '@codemirror/view';
import { defaultKeymap, history, historyKeymap, indentWithTab } from '@codemirror/commands';
import { yaml } from '@codemirror/lang-yaml';
import { HighlightStyle, syntaxHighlighting } from '@codemirror/language';
import { tags } from '@lezer/highlight';

const externalSync = Annotation.define<boolean>();
const editingMode = new Compartment();

const readOnlyMode = [EditorState.readOnly.of(true), EditorView.editable.of(false)];
const editableMode = [EditorState.readOnly.of(false), EditorView.editable.of(true)];

const highlightStyle = HighlightStyle.define([
  { tag: tags.propertyName, color: 'var(--text)', fontWeight: '500' },
  { tag: [tags.bool, tags.number, tags.atom], color: 'var(--yaml-literal)' },
  { tag: tags.string, color: 'var(--yaml-string)' },
  { tag: [tags.punctuation, tags.meta], color: 'var(--muted)' },
  { tag: tags.comment, color: 'var(--muted)', fontStyle: 'italic' },
]);

export type YamlEditorProps = {
  value: string;
  onChange: (value: string) => void;
  ariaLabel: string;
  readOnly?: boolean;
  compact?: boolean;
};
export default function YamlEditor({ value, onChange, ariaLabel, readOnly = false, compact = false }: YamlEditorProps) {
  const host = useRef<HTMLDivElement>(null);
  const view = useRef<EditorView | null>(null);
  const changed = useRef(onChange);
  changed.current = onChange;
  useEffect(() => {
    if (!host.current) return;
    const editor = new EditorView({
      parent: host.current,
      state: EditorState.create({
        doc: value,
        extensions: [
          yaml(),
          syntaxHighlighting(highlightStyle),
          lineNumbers(),
          highlightActiveLine(),
          history(),
          keymap.of([...defaultKeymap, ...historyKeymap, indentWithTab]),
          EditorView.lineWrapping,
          editingMode.of(readOnly ? readOnlyMode : editableMode),
          EditorView.contentAttributes.of({ 'aria-label': ariaLabel, spellcheck: 'false' }),
          EditorView.updateListener.of((update) => {
            if (update.transactions.some((transaction) => transaction.docChanged && !transaction.annotation(externalSync))) {
              changed.current(update.state.doc.toString());
            }
          }),
        ],
      }),
    });
    view.current = editor;
    return () => {
      editor.destroy();
      view.current = null;
    };
  }, [ariaLabel]);
  useEffect(() => {
    const editor = view.current;
    if (editor && editor.state.readOnly !== readOnly) {
      editor.dispatch({ effects: editingMode.reconfigure(readOnly ? readOnlyMode : editableMode) });
    }
  }, [readOnly]);
  useEffect(() => {
    const editor = view.current;
    if (editor && editor.state.doc.toString() !== value)
      editor.dispatch({
        changes: { from: 0, to: editor.state.doc.length, insert: value },
        annotations: externalSync.of(true),
      });
  }, [value]);
  return <div className={`yaml-editor${compact ? ' yaml-editor-compact' : ''}`} ref={host} />;
}
