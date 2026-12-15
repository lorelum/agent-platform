import { lazy, Suspense } from 'react';
import type { YamlEditorProps } from './YamlEditorImpl';
import { Loading } from './Layout';

const DocumentEditor = lazy(() => import('./YamlEditorImpl'));

export function YamlEditor(props: YamlEditorProps) {
  return (
    <Suspense fallback={<Loading label="加载编辑器…" />}>
      <DocumentEditor {...props} />
    </Suspense>
  );
}
