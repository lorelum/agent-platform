export function WorkerReferences({ workers }: { workers: readonly string[] }) {
  if (!workers.length) return <span className="muted">无</span>;
  return (
    <ul
      className="row mono small"
      aria-label={`引用环境，共 ${workers.length} 台`}
      tabIndex={workers.length > 2 ? 0 : undefined}
      style={{
        listStyle: 'none',
        padding: 0,
        gap: 4,
        maxHeight: '4.5rem',
        overflowY: 'auto',
      }}
    >
      {workers.map((id) => (
        <li key={id} className="chip mono">
          {id}
        </li>
      ))}
    </ul>
  );
}
