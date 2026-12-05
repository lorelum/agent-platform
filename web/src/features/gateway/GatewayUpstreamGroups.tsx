import { useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import type { GatewayProtocol, Schemas } from '../../api/client';
import { ApiError, withNetworkGuard } from '../../api/client';
import { deleteGatewayUpstreamGroup, listUpstreamModels, createGatewayUpstreamGroup, updateGatewayUpstreamGroup, renameGatewayUpstream } from './api';
import { listProfiles } from '../assembly/catalog/api';
import { CopyButton, Dialog, EmptyState, ErrorBanner, Field, Icon, Loading, SelectMenu, useEditorDismiss } from '../../shared/ui';
import type { GatewayGroup } from './gateway-helpers';
import { PROTOCOLS, PROTOCOL_LABEL, useGatewayGroups, validateOrigin } from './gateway-helpers';
import './gateway.css';

type Notice = { title: string; tone: 'info' | 'warn'; details?: string[] };

type SaveResult =
  | { kind: 'rename'; result: Schemas['GatewayUpstreamRenameResult'] }
  | { kind: 'saved'; group: GatewayGroup };

export function GatewayUpstreamsTab() {
  const groupsQuery = useGatewayGroups();
  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<GatewayGroup | null>(null);
  const [deleting, setDeleting] = useState<GatewayGroup | null>(null);
  const [probing, setProbing] = useState<GatewayGroup | null>(null);
  const [notice, setNotice] = useState<Notice | null>(null);
  const groups = groupsQuery.data?.groups ?? [];

  function onSaved(result: SaveResult) {
    if (result.kind === 'rename') {
      const { result: rename } = result;
      setNotice({
        title:
          rename.failed.length > 0
            ? `已改名为「${rename.group.alias}」；${rename.failed.length} 个 profile 重绑失败`
            : `已改名为「${rename.group.alias}」，重绑 ${rename.rebound.length} 个 profile`,
        tone: rename.failed.length > 0 ? 'warn' : 'info',
        details: rename.failed.map((failure) => `${failure.profileId}：${failure.reason}`),
      });
    } else {
      setNotice({ title: `已保存「${result.group.alias}」`, tone: 'info' });
    }
    setCreating(false);
    setEditing(null);
  }

  return (
    <div className="stack">
      <div className="gateway-toolbar">
        <div className="row gateway-toolbar-end">
          <button
            type="button"
            className="btn btn-ghost btn-icon-only btn-refresh"
            aria-label="刷新预置组"
            title="刷新预置组"
            onClick={() => void groupsQuery.refetch()}
            disabled={groupsQuery.isFetching}
          >
            <Icon name="refresh" size={14} className={groupsQuery.isFetching ? 'spin' : undefined} />
          </button>
          {groups.length > 0 || groupsQuery.data === undefined ? (
            <button
              type="button"
              className="btn btn-primary btn-small"
              onClick={() => {
                setNotice(null);
                setCreating(true);
              }}
              disabled={groupsQuery.data === undefined}
            >
              <Icon name="plus" size={14} /> 新建预置组
            </button>
          ) : null}
        </div>
      </div>

      {notice !== null ? <NoticeBanner notice={notice} onDismiss={() => setNotice(null)} /> : null}
      <ErrorBanner error={groupsQuery.error} />

      {groupsQuery.isPending && groupsQuery.data === undefined ? (
        <Loading label="正在读取预置组" />
      ) : groupsQuery.data === undefined ? null : groups.length === 0 ? (
        <EmptyState icon="network">
          <strong>暂无预置组</strong>
          <span>创建后才能在各协议的默认槽间切换。</span>
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => {
              setNotice(null);
              setCreating(true);
            }}
          >
            <Icon name="plus" /> 新建预置组
          </button>
        </EmptyState>
      ) : (
        <div className="table-scroll">
          <table className="table gateway-upstreams">
            <thead>
              <tr>
                <th>名称</th>
                <th>地址</th>
                <th>Key 指纹</th>
                <th aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {groups.map((group) => (
                <tr key={group.alias}>
                  <td>
                    <span className="mono strong">{group.alias}</span>
                  </td>
                  <td>
                    <span className="mono gateway-address">{group.baseURL}</span>
                  </td>
                  <td>
                    <span className="gateway-fingerprint">
                      <span className="mono">{group.keyFingerprint}</span>
                      <CopyButton value={group.keyFingerprint} label="复制 key 指纹" />
                    </span>
                  </td>
                  <td className="table-actions">
                    <div className="row gateway-actions">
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
                      <button
                        type="button"
                        className="btn btn-ghost btn-small gateway-danger"
                        onClick={() => {
                          setNotice(null);
                          setDeleting(group);
                        }}
                      >
                        <Icon name="trash" size={14} /> 删除
                      </button>
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {groups.length > 0 ? <p className="list-summary">本页 {groups.length} 个预置组</p> : null}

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
      {deleting !== null ? (
        <DeleteGroupDialog
          group={deleting}
          onClose={() => setDeleting(null)}
          onSaved={(message) => {
            setDeleting(null);
            setNotice({ title: message, tone: 'info' });
          }}
        />
      ) : null}
      {probing !== null ? <ProbeDialog group={probing} onClose={() => setProbing(null)} /> : null}
    </div>
  );
}

function NoticeBanner({ notice, onDismiss }: { notice: Notice; onDismiss: () => void }) {
  return (
    <div
      className={`banner ${notice.tone === 'warn' ? 'banner-warn' : 'banner-info'} gateway-notice`}
      role="status"
    >
      <Icon name={notice.tone === 'warn' ? 'alert' : 'check'} />
      <div>
        <div>{notice.title}</div>
        {notice.details !== undefined && notice.details.length > 0 ? (
          <details className="error-details">
            <summary>查看详情</summary>
            <ul className="gateway-failures">{notice.details.map((detail) => <li key={detail}>{detail}</li>)}</ul>
          </details>
        ) : null}
      </div>
      <button type="button" className="btn btn-ghost btn-icon-only" aria-label="关闭提示" onClick={onDismiss}>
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
  const renaming = mode === 'edit' && group !== undefined && alias.trim() !== group.alias;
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
  const { dismiss, protection } = useEditorDismiss(dirty, mutation.isPending, onClose);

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
      title={mode === 'create' ? '新建预置组' : `编辑「${group?.alias ?? ''}」`}
      onDismiss={dismiss}
      dismissDisabled={mutation.isPending}
    >
      {protection}
      <fieldset className="form-fields stack" disabled={mutation.isPending}>
        {renaming ? (
          <div className="banner banner-info" role="note">
            <Icon name="arrow-right" />
            <div>
              改名不改值；引用该组的 profile 会重绑。
              {refsQuery.isError
                ? ' 引用数读取失败。'
                : refsQuery.isPending
                  ? ' 正在统计引用…'
                  : ` 当前 ${refs ?? 0} 个引用。`}
            </div>
          </div>
        ) : null}
        {mode === 'edit' && !renaming ? (
          <p className="gateway-note">保存只更新组本身；已生效的默认槽仍使用旧值。</p>
        ) : null}
        <div className="stack">
          <label className="form-field">
            <span>标识</span>
            <input
              className="mono"
              value={alias}
              onChange={(event) => {
                setAlias(event.target.value);
                setFormError(null);
              }}
              autoComplete="off"
              spellCheck={false}
            />
          </label>
          <label className="form-field">
            <span>上游地址</span>
            <input
              className="mono"
              value={baseURL}
              onChange={(event) => {
                setBaseURL(event.target.value);
                setFormError(null);
              }}
              disabled={renaming}
              autoComplete="off"
              spellCheck={false}
            />
          </label>
          <label className="form-field">
            <span>API key</span>
            <input
              type="password"
              value={apiKey}
              onChange={(event) => {
                setApiKey(event.target.value);
                setFormError(null);
              }}
              disabled={renaming}
              autoComplete="new-password"
            />
            {!renaming ? <small>{mode === 'create' ? '只写不回显。' : '留空则保持原 key。'}</small> : null}
          </label>
        </div>
        {formError !== null ? (
          <div className="banner banner-error" role="alert">
            {formError}
          </div>
        ) : null}
        <ErrorBanner error={mutation.error} />
        <div className="dialog-actions">
          <button type="button" className="btn" onClick={dismiss} disabled={mutation.isPending}>
            取消
          </button>
          <button type="button" className="btn btn-primary" onClick={submit} disabled={mutation.isPending}>
            {saveLabel}
          </button>
        </div>
      </fieldset>
    </Dialog>
  );
}

function DeleteGroupDialog({
  group,
  onClose,
  onSaved,
}: {
  group: GatewayGroup;
  onClose: () => void;
  onSaved: (message: string) => void;
}) {
  const queryClient = useQueryClient();
  const mutation = useMutation({
    mutationFn: () => withNetworkGuard(() => deleteGatewayUpstreamGroup(group.alias)),
    onSuccess: (result) => {
      void queryClient.invalidateQueries({ queryKey: ['gateway'] });
      void queryClient.invalidateQueries({ queryKey: ['provided'] });
      onSaved(result.existed ? `已删除「${group.alias}」` : `「${group.alias}」已不存在`);
    },
  });

  return (
    <Dialog title={`删除「${group.alias}」`} onDismiss={onClose} dismissDisabled={mutation.isPending}>
      <div className="stack">
        <div className="field-grid">
          <Field label="名称">
            <span className="mono">{group.alias}</span>
          </Field>
          <Field label="地址">
            <span className="mono">{group.baseURL}</span>
          </Field>
          <Field label="Key 指纹">
            <span className="mono">{group.keyFingerprint}</span>
          </Field>
        </div>
        <p className="gateway-note">只删除预置组；已生效的默认槽继续使用现值。</p>
        {mutation.error instanceof ApiError && mutation.error.status === 409 ? (
          <div className="banner banner-error" role="alert">
            <Icon name="alert" />
            <div>
              <div>仍有 profile 引用该组，先改绑再删除。</div>
              <div className="gateway-detail">{mutation.error.message}</div>
            </div>
          </div>
        ) : (
          <ErrorBanner error={mutation.error} />
        )}
        <div className="dialog-actions">
          <button type="button" className="btn" onClick={onClose} disabled={mutation.isPending}>
            取消
          </button>
          <button
            type="button"
            className="btn btn-danger"
            onClick={() => mutation.mutate()}
            disabled={mutation.isPending}
          >
            <Icon name="trash" size={14} /> {mutation.isPending ? '删除中…' : '删除'}
          </button>
        </div>
      </div>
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
        <div className="field-grid">
          <Field label="地址">
            <span className="mono">{group.baseURL}</span>
          </Field>
          <Field label="Key 指纹">
            <span className="mono">{group.keyFingerprint}</span>
          </Field>
        </div>
        <div className="form-field">
          <span>协议</span>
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
        </div>
        <p className="gateway-note">只读取模型目录，不切换默认槽。</p>
        <ErrorBanner error={mutation.error} />
        {mutation.data !== undefined ? (
          <div className="banner banner-info" role="status">
            <Icon name="check" />
            <div>
              {PROTOCOL_LABEL[protocol]} 目录可达 · {mutation.data.models.length} 个模型
            </div>
          </div>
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
