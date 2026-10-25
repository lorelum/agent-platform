// 创建容器弹窗（#154 / #321）。独立文件：Containers.tsx 保持列表职责，激活/创建这类
// 多步表单不塞回列表页（沿用 CatalogActivateDialog 的拆法）。
//
// 后端边界（实现已定，前端对齐，见 issue #154 / #321）：
// - 新建固定采用默认 Codex+OMP，必须明确选择初始 OMP 配置。
// - resources：四项（requests.cpu/memory、limits.cpu/memory）缺一 → 422 → 客户端
//   预校验并点名缺项；模板值 = 后端默认常量（250m/512Mi + 2/4Gi）
// - Idempotency-Key：**required**；同 key 同 body 的重放与新建**报文相同**（202 +
//   Location，不返回 replay 标志）→ 成功文案只能写「已受理」
// - catalogProfileId：仅在 agents 含 codex 时使用；绑定即刻生效（省一次事后激活）
import { useEffect, useRef, useState } from 'react';
import type { Schemas } from '../api/client';
import { withNetworkGuard } from '../api/client';
import { createContainer, listOmpConfigs, listProfiles, type OmpConfigProfile } from '../api/endpoints';
import { Dialog, ErrorBanner, Icon, InfoBanner, Loading, SelectMenu } from '../ui';
import { navigate } from '../router';

/** 资源模板 = 后端默认（internal/resident/lifecycle.go Default*）；改动需与后端同步。 */
const RESOURCES_TEMPLATE = JSON.stringify(
  { requests: { cpu: '250m', memory: '512Mi' }, limits: { cpu: '2', memory: '4Gi' } },
  null,
  2,
);

type ProfileOption = { value: string; label: string; note?: string };

export function CreateContainerDialog({
  onCancel,
  onCreated,
}: {
  onCancel: () => void;
  /** 已受理回调：父级刷新列表 + 展示受理提示（不轮询，与 release/purge 同款纪律）。 */
  onCreated: (containerId: string, status: string) => void;
}) {
  const [name, setName] = useState('');
  const [ompConfigId, setOmpConfigId] = useState('');
  const [ompConfigs, setOmpConfigs] = useState<OmpConfigProfile[] | null>(null);
  const [ompConfigError, setOmpConfigError] = useState<unknown>(null);
  const [advanced, setAdvanced] = useState(false);
  const [resourcesText, setResourcesText] = useState(RESOURCES_TEMPLATE);
  const [configText, setConfigText] = useState('');
  const [profileID, setProfileID] = useState('');
  const [profiles, setProfiles] = useState<ProfileOption[] | null>(null);
  const [profileError, setProfileError] = useState<unknown>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [accepted, setAccepted] = useState<{ id: string; status: string } | null>(null);
  const busyRef = useRef(false);
  // 幂等键：一次表单实例一个，提交重试复用（202 重放不双建）；取消/重开换新键。
  const [idempotencyKey] = useState(() => crypto.randomUUID());

  useEffect(() => {
    let cancelled = false;
    void (async () => {
      try {
        const list = await withNetworkGuard(() => listProfiles());
        if (cancelled) return;
        // 只列 codex：后端对 framework 不匹配返回 409，前端先收口（不引导踩坑）。
        setProfiles(
          list.items
            .filter((profile) => profile.framework === 'codex')
            .map((profile) => ({ value: profile.id, label: `${profile.name}（${profile.id}）` })),
        );
      } catch (err) {
        if (!cancelled) setProfileError(err);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, []);

  useEffect(() => {
    let cancelled = false;
    void (async () => {
      try {
        const list = await withNetworkGuard(listOmpConfigs);
        if (!cancelled) {
          setOmpConfigs(list.items);
          // 只有一份配置时明确预选（页面仍显示该选择）；多份配置必须管理员显式选择。
          if (list.items.length === 1) setOmpConfigId(list.items[0].id);
        }
      } catch (err) {
        if (!cancelled) setOmpConfigError(err);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, []);

  function onSubmit() {
    if (busyRef.current) return;
    setFormError(null);
    setError(null);

    const cleanName = name.trim();
    if (cleanName === '') {
      setFormError('名称必填。');
      return;
    }
    if (cleanName.length > 256) {
      setFormError('名称最长 256 字符（超出后端会拒绝）。');
      return;
    }

    // resources：必须四项齐（后端 422）；错误点名缺项，不给"无效 JSON"这种笼统话。
    let resources: Record<string, unknown>;
    try {
      const parsed: unknown = JSON.parse(resourcesText);
      if (!isPlainObject(parsed)) throw new Error('not-object');
      resources = parsed;
    } catch {
      setFormError('resources 必须是 JSON 对象（模板形如 {"requests":{...},"limits":{...}}）。');
      return;
    }
    const missing = missingResourceFields(resources);
    if (missing.length > 0) {
      setFormError(`resources 缺少必填项：${missing.join('、')}（四项缺一后端即 422）。`);
      return;
    }

    // config：可空；非空必须是 JSON 对象（后端对非对象 422）。
    let config: Record<string, unknown> | null = null;
    if (configText.trim() !== '') {
      try {
        const parsed: unknown = JSON.parse(configText);
        if (!isPlainObject(parsed)) throw new Error('not-object');
        config = parsed;
      } catch {
        setFormError('config 必须是 JSON 对象（可留空）。');
        return;
      }
    }

    if (ompConfigId.trim() === '') {
      setFormError('必须指定一份 OMP 配置（管理员需先在“OMP 配置”中创建并选择）。');
      return;
    }

    const req: Schemas['CreateContainerRequest'] = {
      name: cleanName,
      resources,
      ompConfigId,
    };
    if (config !== null) req.config = config;
    if (profileID !== '') req.catalogProfileId = profileID;

    void (async () => {
      busyRef.current = true;
      setBusy(true);
      try {
        const result = await withNetworkGuard(() => createContainer(req, idempotencyKey));
        setAccepted({ id: result.containerId, status: result.status });
        onCreated(result.containerId, result.status);
      } catch (err) {
        setError(err); // 409（配额满 / 幂等键复用不同 body）、422、网络错误都走既有信封
      } finally {
        busyRef.current = false;
        setBusy(false);
      }
    })();
  }

  if (accepted !== null) {
    return (
      <Dialog title="创建容器" onDismiss={onCancel}>
        <div className="stack">
          <InfoBanner title="创建已受理（202），准备中">
            <div>
              容器 <span className="mono">{accepted.id}</span>（状态 {accepted.status}）已登记，供给链在后台执行。
            </div>
            <div className="banner-meta">
              列表里会先出现 creating（准备中），running 仅表示 Kubernetes Ready 与 IPC 注册，
              不保证原生服务完整健康；可手动刷新查看进展。
            </div>
          </InfoBanner>
          <div className="row">
            <button type="button" className="btn" onClick={onCancel}>
              <Icon name="x" size={14} /> 关闭
            </button>
          </div>
        </div>
      </Dialog>
    );
  }

  return (
    <Dialog title="新建容器" onDismiss={onCancel} dismissDisabled={busy} wide>
      <div className="stack">
        <label className="field-label">
          名称（必填）
          <input
            value={name}
            onChange={(e) => {
              setName(e.target.value);
              setFormError(null);
            }}
            placeholder="如 phone / worker-a"
            autoComplete="off"
          />
        </label>
        <p className="muted">默认常驻环境包含 Codex + OMP，程序资产随完整组合更新。</p>
          <label className="field-label">
            OMP 配置（必选）
            {ompConfigs === null && ompConfigError === null ? <Loading label="读取 OMP 配置列表…" /> : null}
            {ompConfigs !== null ? (
              <>
                <SelectMenu
                  ariaLabel="OMP 配置"
                  value={ompConfigId}
                  onChange={(value) => {
                    setOmpConfigId(value);
                    setFormError(null);
                  }}
                  placeholder="— 选择配置 —"
                  searchable
                  searchPlaceholder="搜索配置名称或 ID"
                  emptyText="还没有 OMP 配置"
                  options={ompConfigs.map((profile) => ({
                    value: profile.id,
                    label: `${profile.name}（${profile.id}）`,
                    note: `version ${profile.version}`,
                  }))}
                />
                {ompConfigs.length === 0 ? (
                  <span className="muted">
                    还没有可选的 OMP 配置。管理员需先在“OMP 配置”页创建并选择统一初始配置。
                    <button
                      type="button"
                      className="btn btn-small"
                      onClick={() => {
                        onCancel();
                        navigate('/agent-config/omp');
                      }}
                    >
                      去创建 OMP 配置
                    </button>
                  </span>
                ) : null}
                <span className="muted">
                  创建时固定该配置的当前内容；之后配置库修改不会自动下发，需在容器上显式“应用并重载”。
                </span>
              </>
            ) : null}
            {ompConfigError !== null ? (
              <span className="muted">
                读取 OMP 配置失败（{ompConfigError instanceof Error ? ompConfigError.message : String(ompConfigError)}），创建 OMP 环境前必须解决。
              </span>
            ) : null}
          </label>

          <label className="field-label">
            关联 catalog profile（可选）
            {profiles === null && profileError === null ? <Loading label="读取 profile 列表…" /> : null}
            {profiles !== null ? (
              <SelectMenu
                ariaLabel="关联 catalog profile"
                value={profileID}
                onChange={setProfileID}
                placeholder="— 不绑定（稍后可激活） —"
                searchable
                searchPlaceholder="搜索 profile 名称或 ID"
                emptyText="没有 codex profile"
                options={[{ value: '', label: '— 不绑定（稍后可激活） —' }, ...profiles]}
              />
            ) : null}
            {profileError !== null ? (
              <span className="muted">
                读取 profile 列表失败（{profileError instanceof Error ? profileError.message : String(profileError)}），可先不绑定。
              </span>
            ) : null}
          </label>

        <button type="button" className="btn btn-small" onClick={() => setAdvanced((v) => !v)}>
          <Icon name="chevron-down" size={14} /> {advanced ? '收起高级项' : '展开高级项（resources / config）'}
        </button>
        {advanced ? (
          <div className="stack">
            <label className="field-label">
              resources（JSON）
              <textarea
                className="textarea"
                rows={7}
                value={resourcesText}
                onChange={(e) => {
                  setResourcesText(e.target.value);
                  setFormError(null);
                }}
                spellCheck={false}
              />
            </label>
            <p className="muted">
              四项必填：requests.cpu / requests.memory / limits.cpu / limits.memory。默认模板即后端默认值。
            </p>
            <label className="field-label">
              config（JSON，可留空）
              <textarea
                className="textarea"
                rows={4}
                value={configText}
                onChange={(e) => {
                  setConfigText(e.target.value);
                  setFormError(null);
                }}
                placeholder="留空 = 不下发期望配置"
                spellCheck={false}
              />
            </label>
          </div>
        ) : null}

        {formError !== null ? (
          <div className="banner banner-error" role="alert">
            {formError}
          </div>
        ) : null}
        <ErrorBanner error={error} />
        <div className="row">
          <button type="button" className="btn btn-primary" onClick={onSubmit} disabled={busy || ompConfigId.trim() === ''}>
            <Icon name={busy ? 'refresh' : 'plus'} size={14} className={busy ? 'spin' : undefined} />{' '}
            {busy ? '提交中…' : '创建'}
          </button>
          <button type="button" className="btn" onClick={onCancel} disabled={busy}>
            取消
          </button>
        </div>
      </div>
    </Dialog>
  );
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

/** 缺项点名：后端要求 requests/limits 的 cpu+memory 四项齐全。 */
function missingResourceFields(resources: Record<string, unknown>): string[] {
  const missing: string[] = [];
  for (const [group, fields] of [
    ['requests', ['cpu', 'memory']],
    ['limits', ['cpu', 'memory']],
  ] as const) {
    const node = resources[group];
    if (!isPlainObject(node)) {
      missing.push(`${group}.*`);
      continue;
    }
    for (const field of fields) {
      const value = node[field];
      if (typeof value !== 'string' || value.trim() === '') missing.push(`${group}.${field}`);
    }
  }
  return missing;
}
