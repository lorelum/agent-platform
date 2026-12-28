import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { isRecord } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { getResidentCandidateOptional, registerResidentCandidate } from './api';
import { CopyButton } from '@/components/Button';
import { ErrorBanner, InfoBanner } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading, PageHeader, PageShell, SectionCard } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';

const capabilityLabels: Readonly<Record<string, string>> = {
  ghVersion: 'gh',
  larkVersion: 'Lark CLI',
  mcpVersion: 'MCP',
  pluginInstallVersion: 'Plugin',
  workerTerminalVersion: 'Worker Terminal',
  workerSkillsVersion: 'Worker Skills',
  ompCustomImageVolumeVersion: 'OMP Custom Image Volume',
};

// Registered capability fields use the *Version naming convention in ResidentCombination.
function extractCapabilities(data: unknown): Array<[string, string]> {
  return Object.entries(isRecord(data) ? data : {}).filter(
    (entry): entry is [string, string] =>
      entry[0].endsWith('Version') && typeof entry[1] === 'string' && entry[1].length > 0,
  );
}

export default function RuntimeAssets() {
  const client = useQueryClient();
  const candidate = useQuery({
    queryKey: queryKeys.runtimeAssets.resident(),
    queryFn: getResidentCandidateOptional,
  });
  const capabilities = extractCapabilities(candidate.data);
  const [editingCandidate, setEditingCandidate] = useState(false);
  const [notice, setNotice] = useState('');

  return (
    <PageShell>
      <PageHeader
        title="运行资产"
        subtitle="登记供新建和显式更新常驻环境的镜像组合。"
        actions={
          <button
            type="button"
            className="btn btn-ghost btn-icon-only btn-refresh"
            aria-label="刷新运行资产"
            title="刷新运行资产"
            disabled={candidate.isFetching}
            onClick={() => void candidate.refetch()}
          >
            <Icon name="refresh" size={14} className={candidate.isFetching ? 'spin' : undefined} />
          </button>
        }
      />

      <div className="stack">
        {notice ? <InfoBanner title={notice} /> : null}
        <SectionCard
          title="常驻运行组合"
          actions={
            candidate.data ? (
              <button
                type="button"
                className="btn btn-primary btn-small"
                onClick={() => setEditingCandidate(true)}
              >
                <Icon name="edit" size={14} /> 登记候选
              </button>
            ) : null
          }
        >
          <div className="stack">
            <ErrorBanner error={candidate.error} />
            {candidate.isPending ? (
              <Loading />
            ) : candidate.data ? (
              <>
                <div className="table-wrap">
                  <table className="table">
                    <thead>
                      <tr>
                        <th>组件</th>
                        <th>版本</th>
                        <th>镜像仓库</th>
                      </tr>
                    </thead>
                    <tbody>
                      {[['公共基座', candidate.data.base], ...Object.entries(candidate.data.agents)].map(
                        ([name, image]) =>
                          typeof image !== 'string' && image ? (
                            <tr key={String(name)}>
                              <td style={{ whiteSpace: 'nowrap' }}>{String(name)}</td>
                              <td style={{ whiteSpace: 'nowrap' }}>
                                <span className="chip mono">{image.tag}</span>
                              </td>
                              <td>
                                <div className="row" style={{ flexWrap: 'nowrap', gap: 6 }}>
                                  <code>{image.repository}</code>
                                  <CopyButton value={`${image.repository}:${image.tag}`} label="复制镜像引用" />
                                </div>
                              </td>
                            </tr>
                          ) : null,
                      )}
                    </tbody>
                  </table>
                </div>
                {capabilities.length > 0 ? (
                  <dl
                    className="candidate-capabilities card-subtle kv-grid"
                    aria-label="已登记候选的能力"
                    style={{ padding: '14px 16px' }}
                  >
                    {capabilities.map(([key, version]) => (
                      <div key={key} className="field">
                        <dt className="field-label">{capabilityLabels[key] ?? key.slice(0, -'Version'.length)}</dt>
                        <dd className="field-value mono">{version}</dd>
                      </div>
                    ))}
                  </dl>
                ) : null}
              </>
            ) : !candidate.error ? (
              <EmptyState icon="layers" compact>
                <h3>尚未登记运行组合</h3>
                <button type="button" className="btn btn-primary" onClick={() => setEditingCandidate(true)}>
                  <Icon name="plus" size={14} /> 登记候选
                </button>
              </EmptyState>
            ) : null}
          </div>
        </SectionCard>

        {editingCandidate ? (
          <CandidateEditor
            initial={candidate.data ?? undefined}
            onClose={() => setEditingCandidate(false)}
            onSaved={() => {
              setEditingCandidate(false);
              setNotice('候选组合已登记');
              void client.invalidateQueries({ queryKey: queryKeys.runtimeAssets.resident() });
            }}
          />
        ) : null}
      </div>
    </PageShell>
  );
}

function CandidateEditor({
  initial,
  onClose,
  onSaved,
}: {
  initial?: Schemas['ResidentCombination'];
  onClose: () => void;
  onSaved: () => void;
}) {
  const [initialManifest] = useState(() => (initial ? JSON.stringify(initial, null, 2) : ''));
  const [manifest, setManifest] = useState(initialManifest);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const dirty = manifest !== initialManifest;
  const dismiss = () => {
    if (!busy) onClose();
  };

  return (
    <Dialog title="登记常驻候选" onDismiss={dismiss} dismissDisabled={busy} wide>
      <form
        className="stack"
        onSubmit={async (event) => {
          event.preventDefault();
          if (busy || !dirty || !manifest.trim()) return;
          setBusy(true);
          setError(null);
          try {
            await registerResidentCandidate(JSON.parse(manifest));
            onSaved();
          } catch (err) {
            setError(err);
          } finally {
            setBusy(false);
          }
        }}
      >
        <fieldset
          className="stack"
          disabled={busy}
          style={{ border: 0, padding: 0, margin: 0, minWidth: 0 }}
        >
          <FormField label="发布候选 JSON" htmlFor="candidate-manifest" hint="现有 Worker 需单独更新。">
            <textarea
              id="candidate-manifest"
              className="mono"
              required
              rows={16}
              spellCheck={false}
              value={manifest}
              onChange={(event) => setManifest(event.target.value)}
            />
          </FormField>
          <ErrorBanner error={error} />
          <div className="dialog-actions">
            <button className="btn" type="button" onClick={dismiss} disabled={busy}>
              取消
            </button>
            <button
              className="btn btn-primary"
              type="submit"
              disabled={busy || !dirty || !manifest.trim()}
            >
              {busy ? '登记中…' : '登记候选'}
            </button>
          </div>
        </fieldset>
      </form>
    </Dialog>
  );
}
