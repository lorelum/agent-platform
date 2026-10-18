package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// 预置上游组的建/删/改名（#156，ADR 0010 扩展；#186 并发契约实装）：组是
// Secret 里的可选键对 upstream-<alias>-base-url / -api-key。纪律不变——
//   - 只碰自己那两个键：JSON Merge Patch，不覆盖生效槽与 Secret 其它键；
//   - 不触碰生效槽：内存快照只持有生效槽两键，组操作不 Apply、generation 不变、
//     数据面不重载；
//   - 凭据不回显：视图只给 baseURL 与 key 指纹（KeyFingerprint，非可逆）。
//
// 并发契约（#186）：写侧 PATCH 携带读取时的 resourceVersion 前置条件——
// 「读-判-写」窗口内的并发写（另一控制台会话或 kubectl）会让前置条件失效，
// 外壳重读重判一次，仍冲突返回 409。唯一性/rename 守卫由此从 best-effort
//（旧注释自认"人手操作不会并发撞同一对值"）升级为机制保证；集群侧手 patch
// 直接改键仍可绕过守卫（它不经网关，ADR 0011 的该边界不变），但不会再与
// 网关自身的并发写交错出半应用状态。

// UpstreamGroupView 是预置组的非敏感视图（openapi/gateway.yaml UpstreamGroupView）。
type UpstreamGroupView struct {
	Alias          string `json:"alias"`
	BaseURL        string `json:"baseURL"`
	KeyFingerprint string `json:"keyFingerprint"`
}

// groupConflictRetries —— 前置条件冲突后的重读重判次数（1 = 共两轮）。
// 第二轮仍冲突说明外部写密集，交回 409 让 UI 提示重试，不无限竞争。
const groupConflictRetries = 1

// rvWrite 组操作外壳：读（带 rv）→ 判/写（op 内做检查与带前置条件的 PATCH）
// → ErrSecretConflict 时重读重判 → 仍冲突映射为 ErrUpstreamGroupConflict。
// op 返回的其它错误原样上抛；op 不写入（幂等命中）时返回 nil 即可。
func (s *Store) rvWrite(ctx context.Context, op func(fields map[string][]byte, rv string) error) error {
	for attempt := 0; ; attempt++ {
		fields, rv, err := s.readSecretFields(ctx)
		if err != nil {
			return err
		}
		err = op(fields, rv)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrSecretConflict) {
			return err
		}
		if attempt >= groupConflictRetries {
			return fmt.Errorf("%w: Secret 并发修改冲突（已重读重判 %d 次），请重试", ErrUpstreamGroupConflict, groupConflictRetries)
		}
		// 前置条件失效：窗口内有并发写，重读最新值再判一次
	}
}

// aliasFromPresetBaseURLKey 从组 baseURL 键名解析别名；非组键或形状不合规返回空串。
// 与 control-plane 侧 internal/k8s/upstream.go 同一规则，两侧各自测试钉住
// （不共享包是为守住 ADR 0003 的 stdlib-only 依赖闭包）。
func aliasFromPresetBaseURLKey(key string) string {
	if !strings.HasPrefix(key, presetBaseURLPrefix) || !strings.HasSuffix(key, presetBaseURLSuffix) {
		return ""
	}
	alias := strings.TrimSuffix(strings.TrimPrefix(key, presetBaseURLPrefix), presetBaseURLSuffix)
	if !ValidUpstreamAlias(alias) {
		return ""
	}
	return alias
}

// readSecretFields 读一次 Secret 原始字段与当前 resourceVersion（组操作统一
// 入口；超时与写回同一档）。rv 供写侧前置条件使用。
func (s *Store) readSecretFields(ctx context.Context) (map[string][]byte, string, error) {
	getCtx, cancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
	defer cancel()
	data, rv, err := s.secret.Get(getCtx)
	if err != nil {
		return nil, "", fmt.Errorf("读取预置上游组: %w", err)
	}
	return data.Fields, rv, nil
}

// conflictingGroup 返回与给定取值规范形相同的另一个组的别名；无冲突返回空串。
// 旧组可能保留 :80/:443 等非规范写法，必须经同一矩阵规范化后再比较，否则等价
// 地址可绕过整对值唯一约束，令生效组判定歧义。
func conflictingGroup(fields map[string][]byte, self, baseURL, apiKey string, matrix UpstreamMatrixPolicy) string {
	for key := range fields {
		alias := aliasFromPresetBaseURLKey(key)
		if alias == "" || alias == self {
			continue
		}
		origin, err := validateUpstreamOrigin(strings.TrimSpace(string(fields[key])), matrix)
		if err == nil && origin.String() == baseURL &&
			strings.TrimSpace(string(fields[PresetAPIKeyKey(alias)])) == apiKey {
			return alias
		}
	}
	return ""
}

// upstreamGroupView 从 Secret 字段构造组视图。指纹按 TrimSpace 后的值计算——与
// 激活路径一致（activate 也是 trim 后拷入生效槽），保证"组列表指纹 == 激活后
// 生效槽指纹"这条对账口径成立。
func upstreamGroupView(fields map[string][]byte, alias string) UpstreamGroupView {
	baseURL := strings.TrimSpace(string(fields[PresetBaseURLKey(alias)]))
	apiKey := strings.TrimSpace(string(fields[PresetAPIKeyKey(alias)]))
	return UpstreamGroupView{Alias: alias, BaseURL: baseURL, KeyFingerprint: KeyFingerprint(apiKey)}
}

// PutUpstreamGroup 建/整体替换一个预置组：取值校验与 PUT /admin/config 同一矩阵
// （origin 形状 + key 校验），整对值唯一（与另一组全等即 409），同值幂等（不写
// Secret、rv 不动）。写入带 rv 前置条件，并发外部写触发重读重判（#186）。
func (s *Store) PutUpstreamGroup(ctx context.Context, alias, baseURL, apiKey string) (UpstreamGroupView, error) {
	if !ValidUpstreamAlias(alias) {
		return UpstreamGroupView{}, fmt.Errorf("%w: 别名须匹配 ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$（<=63）", ErrUpstreamConfigInvalid)
	}
	origin, err := validateUpstreamOrigin(baseURL, s.opts.Matrix)
	if err != nil {
		return UpstreamGroupView{}, fmt.Errorf("%w: %s", ErrUpstreamConfigInvalid, err)
	}
	if err := ValidateUpstreamAPIKey(apiKey); err != nil {
		return UpstreamGroupView{}, fmt.Errorf("%w: %s", ErrUpstreamConfigInvalid, err)
	}
	var view UpstreamGroupView
	err = s.rvWrite(ctx, func(fields map[string][]byte, rv string) error {
		normalized := origin.String()
		if other := conflictingGroup(fields, alias, normalized, apiKey, s.opts.Matrix); other != "" {
			return fmt.Errorf("%w: 取值与预置组 %q 完全相同（同 baseURL+key 的两组会让生效组判定歧义）", ErrUpstreamGroupConflict, other)
		}
		if strings.TrimSpace(string(fields[PresetBaseURLKey(alias)])) == normalized &&
			strings.TrimSpace(string(fields[PresetAPIKeyKey(alias)])) == apiKey {
			view = upstreamGroupView(fields, alias) // 幂等：同值重复提交不写 Secret
			return nil
		}
		patchCtx, cancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
		defer cancel()
		if _, _, err := s.secret.Patch(patchCtx, map[string][]byte{
			PresetBaseURLKey(alias): []byte(normalized),
			PresetAPIKeyKey(alias):  []byte(apiKey),
		}, nil, rv); err != nil {
			return err // ErrSecretConflict 由 rvWrite 接住重读重判
		}
		view = UpstreamGroupView{Alias: alias, BaseURL: normalized, KeyFingerprint: KeyFingerprint(apiKey)}
		return nil
	})
	if err != nil {
		return UpstreamGroupView{}, err
	}
	return view, nil
}

// DeleteUpstreamGroup 删除该组两键（键不存在即 existed=false，幂等、不写 Secret）。
// 不触碰生效槽：生效槽持有的是值的拷贝，删组不影响运行中的上游，只让生效组判定
// 变为「无匹配组」。删除清单按带 rv 的最新读取计算（#186：并发建组不会被过期
// 读取漏删）。
func (s *Store) DeleteUpstreamGroup(ctx context.Context, alias string) (bool, error) {
	if !ValidUpstreamAlias(alias) {
		return false, fmt.Errorf("%w: 别名须匹配 ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$（<=63）", ErrUpstreamConfigInvalid)
	}
	existed := false
	err := s.rvWrite(ctx, func(fields map[string][]byte, rv string) error {
		var remove []string
		for _, key := range []string{PresetBaseURLKey(alias), PresetAPIKeyKey(alias)} {
			if _, ok := fields[key]; ok {
				remove = append(remove, key)
			}
		}
		if len(remove) == 0 {
			existed = false
			return nil
		}
		patchCtx, cancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
		defer cancel()
		if _, _, err := s.secret.Patch(patchCtx, nil, remove, rv); err != nil {
			return err
		}
		existed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return existed, nil
}

// RenameUpstreamGroup 改别名（只换键名，值原样搬）：同一次 PATCH 内增新键 + 置 null
// 删旧键，不存在只改一半的中间态。源组未定义 → ErrUpstreamAliasNotFound；目标名已
// 占用 → ErrUpstreamGroupConflict。不触碰生效槽——生效槽持有值的拷贝，且生效组判定
// 按值全等会自动跟到新名；profile 引用由控制面编排重绑（网关不管引用）。
// 搬迁值与目标检查都基于带 rv 的最新读取（#186：并发改源搬的是最新值，并发占目标
// 在重读重判后拒绝）。
func (s *Store) RenameUpstreamGroup(ctx context.Context, alias, newAlias string) (UpstreamGroupView, error) {
	if !ValidUpstreamAlias(alias) || !ValidUpstreamAlias(newAlias) {
		return UpstreamGroupView{}, fmt.Errorf("%w: 别名须匹配 ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$（<=63）", ErrUpstreamConfigInvalid)
	}
	if alias == newAlias {
		return UpstreamGroupView{}, fmt.Errorf("%w: 新别名与源别名相同", ErrUpstreamConfigInvalid)
	}
	var view UpstreamGroupView
	err := s.rvWrite(ctx, func(fields map[string][]byte, rv string) error {
		rawBase, hasBase := fields[PresetBaseURLKey(alias)]
		rawKey, hasKey := fields[PresetAPIKeyKey(alias)]
		if !hasBase || !hasKey || strings.TrimSpace(string(rawBase)) == "" || strings.TrimSpace(string(rawKey)) == "" {
			return fmt.Errorf("%w: %s", ErrUpstreamAliasNotFound, alias)
		}
		if _, ok := fields[PresetBaseURLKey(newAlias)]; ok {
			return fmt.Errorf("%w: 目标别名 %q 已存在", ErrUpstreamGroupConflict, newAlias)
		}
		if _, ok := fields[PresetAPIKeyKey(newAlias)]; ok {
			return fmt.Errorf("%w: 目标别名 %q 已存在", ErrUpstreamGroupConflict, newAlias)
		}
		view = upstreamGroupView(fields, alias)
		view.Alias = newAlias
		// 改名不收紧历史组准入；合法地址的响应与列表使用同一规范形。
		if origin, err := validateUpstreamOrigin(view.BaseURL, s.opts.Matrix); err == nil {
			view.BaseURL = origin.String()
		}
		patchCtx, cancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
		defer cancel()
		if _, _, err := s.secret.Patch(patchCtx, map[string][]byte{
			PresetBaseURLKey(newAlias): rawBase,
			PresetAPIKeyKey(newAlias):  rawKey,
		}, []string{PresetBaseURLKey(alias), PresetAPIKeyKey(alias)}, rv); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return UpstreamGroupView{}, err
	}
	return view, nil
}
