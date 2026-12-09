export function WorkerReferences({ workers }: { workers: readonly string[] }) {
  if (!workers.length) return <span className="muted">无</span>;
  return <ul className="cli-worker-list mono" aria-label={`引用环境，共 ${workers.length} 台`} tabIndex={workers.length > 2 ? 0 : undefined}>
    {workers.map(id => <li key={id}>{id}</li>)}
  </ul>;
}
