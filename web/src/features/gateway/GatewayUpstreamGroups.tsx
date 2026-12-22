import { useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import type { GatewayProtocol, Schemas } from '@/api/client';
import { ApiError, withNetworkGuard } from '@/api/client';
import {
  createGatewayUpstreamGroup,
  deleteGatewayUpstreamGroup,
  listUpstreamModels,
  renameGatewayUpstream,
  updateGatewayUpstreamGroup,
} from './api';
import { listProfiles } from '@/features/agent-config/codex/api';
import { ActionButton, CopyButton } from '@/components/Button';
import { ErrorBanner, FeedbackBanner, useToast } from '@/components/Feedback';
import { FormField, PasswordInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Field, Loading } from '@/components/Layout';
import { ConfirmDialog, Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import type { GatewayGroup } from './gateway-helpers';
import { PROTOCOLS, PROTOCOL_LABEL, useGatewayOverview, validateOrigin } from './gateway-helpers';

type Notice = { title: string; tone: 'info' | 'warn'; details?: string[] };

type SaveResult =
  | { kind: 'rename'; result: Schemas['GatewayUpstreamRenameResult'] }
  | { kind: 'saved'; group: GatewayGroup };

export function GatewayUpstreamsTab() {
  const queryClient = useQueryClient();
  const toast = useToast();
  const groupsQuery = useGatewayOverview();
  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<GatewayGroup | null>(null);
  const [probing, setProbing] = useState<GatewayGroup | null>(null);
  const [confirmDelete, setConfirmDelete] = useState<GatewayGroup | null>(null);
  const [deletingAlias, setDeletingAlias] = useState<string | null>(null);
  const [deleteError, setDeleteError] = useState<unknown>(null);
  const [notice, setNotice] = useState<Notice | null>(null);
  const groups = groupsQuery.data?.groups ?? [];

  function onSaved(result: SaveResult) {
    setDeleteError(null);
    if (result.kind === 'rename') {
      const { result: rename } = result;
      if (rename.failed.length > 0) {
        setNotice({
          title: `已改名为「${rename.group.alias}」；${rename.failed.length} 个配置重绑失败`,
          tone: 'warn',
          details: rename.failed.map((failure) => `${failure.profileId}：${failure.reason}`),
        });
      } else {
        setNotice(null);
        toast.success(`已改名为「${rename.group.alias}」，重绑 ${rename.rebound.length} 个配置`);
      }
    } else {
      setNotice(null);
      toast.success(`已保存上游预设「${result.group.alias}」`);
    }
    setCreating(false);
    setEditing(null);
  }

  async function handleDelete(group: GatewayGroup) {
    setNotice(null);
    setDeleteError(null);
    setDeletingAlias(group.alias);
    try {
      const result = await withNetworkGuard(() => deleteGatewayUpstreamGroup(group.alias));
      setConfirmDelete(null);
      void queryClient.invalidateQueries({ queryKey: ['gateway'] });
      void queryClient.invalidateQueries({ queryKey: ['provided'] });
      toast.success(result.existed ? `已删除上游预设「${group.alias}」` : `上游预设「${group.alias}」已不存在`);
    } catch (err) {
      setDeleteError(err);
    } finally {
      setDeletingAlias(null);
    }
  }

  return (
    <div className="stack">
      <div className="page-toolbar">
        <div className="toolbar-group" style={{ marginLeft: 'auto' }}>
          <button
            type="button"
            className="btn btn-ghost btn-icon-only btn-refresh"
            aria-label="刷新上游预设"
            title="刷新上游预设"
            onClick={() => void groupsQuery.refetch()}
            disabled={groupsQuery.isFetching}
          >
            <Icon name="refresh" size={14} className={groupsQuery.isFetching ? 'spin' : undefined} />
          </button>
          {groups.length > 0 ? (
            <button
              type="button"
              className="btn btn-primary btn-small"
              onClick={() => {
                setNotice(null);
                setDeleteError(null);
                setCreating(true);
              }}
              disabled={groupsQuery.data === undefined}
            >
              <Icon name="plus" size={14} /> 新建上游预设
            </button>
          ) : null}
        </div>
      </div>

      {notice !== null ? <NoticeBanner notice={notice} onDismiss={() => setNotice(null)} /> : null}
      <ErrorBanner error={groupsQuery.error} />

      {groupsQuery.isPending && groupsQuery.data === undefined ? (
        <Loading label="正在读取上游预设" />
      ) : groupsQuery.data === undefined ? null : groups.length === 0 ? (
        <EmptyState icon="network">
          <h3>暂无上游预设</h3>
          <p>将模型供应商地址与 API Key 保存为命名预设，方便在协议路由中一键切换与复用。</p>
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => {
              setNotice(null);
              setDeleteError(null);
              setCreating(true);
            }}
          >
            <Icon name="plus" size={14} /> 新建上游预设
          </button>
        </EmptyState>
      ) : (
        <div className="table-wrap">
          <table className="table">
            <thead>
              <tr>
                <th style={{ whiteSpace: 'nowrap' }}>名称</th>
                <th style={{ minWidth: 220 }}>地址</th>
                <th style={{ whiteSpace: 'nowrap' }}>Key 指纹</th>
                <th className="col-actions" aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {groups.map((group) => (
                <tr key={group.alias}>
                  <td style={{ whiteSpace: 'nowrap' }}>
                    <span className="mono" style={{ fontWeight: 600 }}>
                      {group.alias}
                    </span>
                  </td>
                  <td style={{ minWidth: 220, whiteSpace: 'nowrap' }}>
                    <span className="mono" style={{ whiteSpace: 'nowrap' }}>
                      {group.baseURL}
                    </span>
                  </td>
                  <td style={{ whiteSpace: 'nowrap' }}>
                    <span className="row" style={{ flexWrap: 'nowrap', gap: 4, whiteSpace: 'nowrap' }}>
                      <span className="mono">{group.keyFingerprint}</span>
                      <CopyButton value={group.keyFingerprint} label="复制 key 指纹" />
                    </span>
                  </td>
                  <td className="col-actions">
                    <div className="row" style={{ flexWrap: 'nowrap', gap: 4 }}>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => setEditing(group)}
                      >
                        <Icon name="edit" size={14} /> 编辑
                      </button>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => setProbing(group)}
                      >
                        <Icon name="search" size={14} /> 探测
                      </button>
                      <ActionButton
                        label="删除"
                        busyLabel="删除中…"
                        icon="trash"
                        tone="danger"
                        busy={deletingAlias === group.alias}
                        disabled={deletingAlias !== null}
                        onClick={() => {
                          setDeleteError(null);
                          setConfirmDelete(group);
                        }}
                      />
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {creating ? (
        <GroupForm mode="create" groups={groups} onClose={() => setCreating(false)} onSaved={onSaved} />
      ) : null}
      {editing !== null ? (
        <GroupForm
          mode="edit"
          group={editing}
          groups={groups}
          onClose={() => setEditing(null)}
          onSaved={onSaved}
        />
      ) : null}
      {probing !== null ? <ProbeDialog group={probing} onClose={() => setProbing(null)} /> : null}
      {confirmDelete !== null ? (
        <ConfirmDialog
          title={`删除上游组「${confirmDelete.alias}」？`}
          description="删除后该上游组的配置与 API Key 凭据将无法恢复；若仍有模型配置引用，需先改绑后再删除。"
          tone="danger"
          confirmLabel="确认删除"
          busyLabel="删除中…"
          busy={deletingAlias === confirmDelete.alias}
          error={deleteError instanceof ApiError && deleteError.status === 409 ? null : deleteError}
          onConfirm={() => handleDelete(confirmDelete)}
          onCancel={() => {
            if (deletingAlias === null) {
              setConfirmDelete(null);
              setDeleteError(null);
            }
          }}
        >
          {deleteError instanceof ApiError && deleteError.status === 409 ? (
            <FeedbackBanner tone="danger" title="仍有模型配置引用该预设，请先改绑后再删除。">
              <span className="muted small" style={{ overflowWrap: 'anywhere' }}>
                {deleteError.message}
              </span>
            </FeedbackBanner>
          ) : null}
        </ConfirmDialog>
      ) : null}
    </div>
  );
}

function NoticeBanner({ notice, onDismiss }: { notice: Notice; onDismiss: () => void }) {
  return (
    <div
      className={`banner ${notice.tone === 'warn' ? 'banner-warn' : 'banner-info'}`}
      role="status"
    >
      <Icon name={notice.tone === 'warn' ? 'alert' : 'check-circle'} size={16} />
      <div className="banner-body">
        <div>{notice.title}</div>
        {notice.details !== undefined && notice.details.length > 0 ? (
          <details className="error-details">
            <summary>查看详情</summary>
            <ul
              style={{
                margin: '6px 0 0',
                paddingLeft: 18,
                fontSize: 'var(--text-xs)',
                maxHeight: 140,
                overflowY: 'auto',
              }}
            >
              {notice.details.map((detail) => (
                <li key={detail}>{detail}</li>
              ))}
            </ul>
          </details>
        ) : null}
      </div>
      <button
        type="button"
        className="btn btn-ghost btn-icon-only btn-small"
        aria-label="关闭提示"
        onClick={onDismiss}
      >
        <Icon name="x" size={14} />
      </button>
    </div>
  );
}

function GroupForm({
  mode,
  group,
  groups,
  onClose,
  onSaved,
}: {
  mode: 'create' | 'edit';
  group?: GatewayGroup;
  groups: GatewayGroup[];
  onClose: () => void;
  onSaved: (result: SaveResult) => void;
}) {
  const queryClient = useQueryClient();
  const [alias, setAlias] = useState(group?.alias ?? '');
  const [baseURL, setBaseURL] = useState(group?.baseURL ?? '');
  const [apiKey, setApiKey] = useState('');
  const [formError, setFormError] = useState<string | null>(null);
  const renaming = mode === 'edit' && alias.trim() !== group?.alias;
  const editingConnection = mode === 'edit' && (baseURL !== group?.baseURL || apiKey !== '');
  const renameTarget = renaming
    ? (groups.find((item) => item.alias === alias.trim() && item.alias !== group?.alias) ?? null)
    : null;
  const refsQuery = useQuery({
    queryKey: ['catalog', 'profiles', 'all'],
    queryFn: () => withNetworkGuard(listProfiles),
    enabled: renaming,
  });
  const refs =
    refsQuery.data?.items.filter((profile) => profile.upstreamAlias === group?.alias).length ?? null;
  const mutation = useMutation({
    mutationFn: async (): Promise<SaveResult> => {
      if (renaming && group !== undefined) {
        const result = await withNetworkGuard(() =>
          renameGatewayUpstream(group.alias, { newAlias: alias.trim() }),
        );
        return { kind: 'rename', result };
      }
      const saved = await withNetworkGuard(() =>
        mode === 'create'
          ? createGatewayUpstreamGroup(alias.trim(), { baseURL: baseURL.trim(), apiKey })
          : updateGatewayUpstreamGroup(alias.trim(), {
              ...(baseURL.trim() === group?.baseURL ? {} : { baseURL: baseURL.trim() }),
              ...(apiKey === '' ? {} : { apiKey }),
            }),
      );
      return { kind: 'saved', group: saved };
    },
    onSuccess: (result) => {
      setApiKey('');
      void queryClient.invalidateQueries({ queryKey: ['gateway'] });
      void queryClient.invalidateQueries({ queryKey: ['provided'] });
      void queryClient.invalidateQueries({ queryKey: ['catalog'] });
      onSaved(result);
    },
  });
  const dirty = alias !== (group?.alias ?? '') || baseURL !== (group?.baseURL ?? '') || apiKey !== '';
  const dismiss = () => {
    if (!mutation.isPending) onClose();
  };

  function submit() {
    if (mutation.isPending) return;
    setFormError(null);
    const nextAlias = alias.trim();
    const nextBaseURL = baseURL.trim();
    const nextAPIKey = apiKey;
    if (nextAlias.length > 63 || !/^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/.test(nextAlias)) {
      setFormError('标识使用小写字母、数字或中划线，最长 63 字符。');
      return;
    }
    if (renaming) {
      if (renameTarget !== null) {
        setFormError(`名称「${nextAlias}」已被其他组占用。`);
        return;
      }
      mutation.mutate();
      return;
    }
    if (nextBaseURL === '') {
      setFormError('地址必填。');
      return;
    }
    const invalid = validateOrigin(nextBaseURL);
    if (invalid !== null) {
      setFormError(invalid);
      return;
    }
    if (mode === 'create' && nextAPIKey === '') {
      setFormError('key 必填。');
      return;
    }
    mutation.mutate();
  }

  const saveLabel = mutation.isPending
    ? '保存中…'
    : renaming
      ? '保存标识'
      : mode === 'create'
        ? '创建'
        : '保存';

  return (
    <Dialog
      title={mode === 'create' ? '新建上游预设' : `编辑 · ${group?.alias}`}
      onDismiss={dismiss}
      dismissDisabled={mutation.isPending}
    >
      <fieldset
        className="stack"
        disabled={mutation.isPending}
        style={{ border: 0, padding: 0, margin: 0, minWidth: 0 }}
      >
        {renaming ? (
          <FeedbackBanner tone="info">
            <span>
              只修改标识，不更换生效连接。引用旧标识的模型目录将重新绑定。
              {refsQuery.isError
                ? ' 引用数读取失败。'
                : refsQuery.isPending
                  ? ' 正在统计引用…'
                  : ` 当前 ${refs ?? 0} 个引用。`}
            </span>
          </FeedbackBanner>
        ) : null}
        {mode === 'edit' && !renaming ? (
          <p className="form-hint">保存只更新预设本身；已在协议路由生效的配置仍保持当前值。</p>
        ) : null}
        <div className="stack">
          <FormField label="标识" htmlFor="gateway-group-alias">
            <input
              id="gateway-group-alias"
              className="mono"
              value={alias}
              disabled={editingConnection}
              onChange={(event) => {
                setAlias(event.target.value);
                setFormError(null);
              }}
              autoComplete="off"
              spellCheck={false}
            />
          </FormField>
          {!renaming ? (
            <>
              <FormField label="上游地址" htmlFor="gateway-group-base-url">
                <input
                  id="gateway-group-base-url"
                  className="mono"
                  value={baseURL}
                  onChange={(event) => {
                    setBaseURL(event.target.value);
                    setFormError(null);
                  }}
                  autoComplete="off"
                  spellCheck={false}
                />
              </FormField>
              <FormField
                label="API key"
                htmlFor="gateway-group-api-key"
                hint={mode === 'create' ? '只写不回显。' : '留空则保持原 key。'}
              >
                <PasswordInput
                  id="gateway-group-api-key"
                  value={apiKey}
                  onChange={(event) => {
                    setApiKey(event.target.value);
                    setFormError(null);
                  }}
                  autoComplete="new-password"
                  disabled={mutation.isPending}
                />
              </FormField>
            </>
          ) : null}
        </div>
        {formError !== null ? <FeedbackBanner tone="danger">{formError}</FeedbackBanner> : null}
        <ErrorBanner error={mutation.error} />
        <div className="dialog-actions">
          <button type="button" className="btn" onClick={dismiss} disabled={mutation.isPending}>
            取消
          </button>
          <button
            type="button"
            className="btn btn-primary"
            onClick={submit}
            disabled={mutation.isPending || !dirty || (renaming && alias.trim() === group?.alias)}
          >
            {saveLabel}
          </button>
        </div>
      </fieldset>
    </Dialog>
  );
}

function ProbeDialog({ group, onClose }: { group: GatewayGroup; onClose: () => void }) {
  const [protocol, setProtocol] = useState<GatewayProtocol>('responses');
  const mutation = useMutation({
    mutationFn: () => withNetworkGuard(() => listUpstreamModels(group.alias, protocol)),
  });

  return (
    <Dialog title={`目录探测 · ${group.alias}`} onDismiss={onClose} dismissDisabled={mutation.isPending}>
      <div className="stack">
        <div className="kv-grid">
          <Field label="地址">
            <span className="mono">{group.baseURL}</span>
          </Field>
          <Field label="Key 指纹">
            <span className="mono">{group.keyFingerprint}</span>
          </Field>
        </div>
        <FormField label="协议">
          <SelectMenu
            ariaLabel="探测协议"
            value={protocol}
            options={PROTOCOLS.map((item) => ({ value: item, label: PROTOCOL_LABEL[item] }))}
            onChange={(value) => {
              if (value === 'responses' || value === 'chat' || value === 'messages') {
                setProtocol(value);
                mutation.reset();
              }
            }}
            disabled={mutation.isPending}
          />
        </FormField>
        <p className="form-hint">只读取模型目录，不切换默认槽。</p>
        <ErrorBanner error={mutation.error} />
        {mutation.data !== undefined ? (
          <FeedbackBanner tone="success">
            <span>
              {PROTOCOL_LABEL[protocol]} 目录可达 · {mutation.data.models.length} 个模型
            </span>
          </FeedbackBanner>
        ) : null}
        <div className="dialog-actions">
          <button type="button" className="btn" onClick={onClose} disabled={mutation.isPending}>
            关闭
          </button>
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => mutation.mutate()}
            disabled={mutation.isPending}
          >
            {mutation.isPending ? '探测中…' : '开始探测'}
          </button>
        </div>
      </div>
    </Dialog>
  );
}
