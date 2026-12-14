import { lazy, Suspense } from 'react';
import type { YamlEditorProps } from '../shared/YamlEditor';
import { Loading } from './Layout';

const DocumentEditor = lazy(() => import('../shared/YamlEditor'));

export function YamlEditor(props: YamlEditorProps) {
  return (
    <Suspense fallback={<Loading label="加载编辑器…" />}>
      <DocumentEditor {...props} />
    </Suspense>
  );
}
