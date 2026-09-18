package gateway

import (
	"context"
	"fmt"
	"strings"
)

// 预置上游组的建/删/改名（#156，ADR 0010 扩展）：组是 Secret 里的可选键对
// upstream-<alias>-base-url / -api-key。三件事都遵守同一条纪律——
//   - 只碰自己那两个键：JSON Merge Patch，不覆盖生效槽与 Secret 其它键；
//   - 不触碰生效槽：内存快照只持有生效槽两键，组操作不 Apply、generation 不变、
//     数据面不重载；
//   - 凭据不回显：视图只给 baseURL 与 key 指纹（KeyFingerprint，非可逆）。
//
// 组操作是"读-改-写"（单次 GET → 单次 PATCH）。并发写各写自己的键不会互相覆盖
// （merge patch 只动指定键），唯一性守卫是尽力而为的检查——两个并发同名同值请求
// 理论上都能过守卫，这属于可接受的边界（人手操作不会并发撞同一对值）。

// UpstreamGroupView 是预置组的非敏感视图（openapi/gateway.yaml UpstreamGroupView）。
type UpstreamGroupView struct {
	Alias          string `json:"alias"`
	BaseURL        string `json:"baseURL"`
	KeyFingerprint string `json:"keyFingerprint"`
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

// readSecretFields 读一次 Secret 原始字段（组操作统一入口；超时与写回同一档）。
func (s *Store) readSecretFields(ctx context.Context) (map[string][]byte, error) {
	getCtx, cancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
	defer cancel()
	data, _, err := s.secret.Get(getCtx)
	if err != nil {
		return nil, fmt.Errorf("读取预置上游组: %w", err)
	}
	return data.Fields, nil
}

// conflictingGroup 返回与给定取值（TrimSpace 比较，与激活/取数路径的读取口径一致）
// 完全相同的另一个组的别名；无冲突返回空串。同值两组会让生效组判定落到字典序
// 兜底、「生效中」标记漂移——故在建/改时直接拒绝。
func conflictingGroup(fields map[string][]byte, self, baseURL, apiKey string) string {
	for key := range fields {
		alias := aliasFromPresetBaseURLKey(key)
		if alias == "" || alias == self {
			continue
		}
		if strings.TrimSpace(string(fields[key])) == baseURL &&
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
// Secret、rv 不动）。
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
	fields, err := s.readSecretFields(ctx)
	if err != nil {
		return UpstreamGroupView{}, err
	}
	normalized := origin.String()
	if other := conflictingGroup(fields, alias, normalized, apiKey); other != "" {
		return UpstreamGroupView{}, fmt.Errorf("%w: 取值与预置组 %q 完全相同（同 baseURL+key 的两组会让生效组判定歧义）", ErrUpstreamGroupConflict, other)
	}
	if strings.TrimSpace(string(fields[PresetBaseURLKey(alias)])) == normalized &&
		strings.TrimSpace(string(fields[PresetAPIKeyKey(alias)])) == apiKey {
		return upstreamGroupView(fields, alias), nil // 幂等：同值重复提交不写 Secret
	}
	patchCtx, cancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
	defer cancel()
	if _, err := s.secret.Patch(patchCtx, map[string][]byte{
		PresetBaseURLKey(alias): []byte(normalized),
		PresetAPIKeyKey(alias):  []byte(apiKey),
	}, nil); err != nil {
		return UpstreamGroupView{}, fmt.Errorf("写入预置上游组: %w", err)
	}
	return UpstreamGroupView{Alias: alias, BaseURL: normalized, KeyFingerprint: KeyFingerprint(apiKey)}, nil
}

// DeleteUpstreamGroup 删除该组两键（键不存在即 existed=false，幂等、不写 Secret）。
// 不触碰生效槽：生效槽持有的是值的拷贝，删组不影响运行中的上游，只让生效组判定
// 变为「无匹配组」。
func (s *Store) DeleteUpstreamGroup(ctx context.Context, alias string) (bool, error) {
	if !ValidUpstreamAlias(alias) {
		return false, fmt.Errorf("%w: 别名须匹配 ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$（<=63）", ErrUpstreamConfigInvalid)
	}
	fields, err := s.readSecretFields(ctx)
	if err != nil {
		return false, err
	}
	var remove []string
	for _, key := range []string{PresetBaseURLKey(alias), PresetAPIKeyKey(alias)} {
		if _, ok := fields[key]; ok {
			remove = append(remove, key)
		}
	}
	if len(remove) == 0 {
		return false, nil
	}
	patchCtx, cancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
	defer cancel()
	if _, err := s.secret.Patch(patchCtx, nil, remove); err != nil {
		return false, fmt.Errorf("删除预置上游组: %w", err)
	}
	return true, nil
}

// RenameUpstreamGroup 改别名（只换键名，值原样搬）：同一次 PATCH 内增新键 + 置 null
// 删旧键，不存在只改一半的中间态。源组未定义 → ErrUpstreamAliasNotFound；目标名已
// 占用 → ErrUpstreamGroupConflict。不触碰生效槽——生效槽持有值的拷贝，且生效组判定
// 按值全等会自动跟到新名；profile 引用由控制面编排重绑（网关不管引用）。
func (s *Store) RenameUpstreamGroup(ctx context.Context, alias, newAlias string) (UpstreamGroupView, error) {
	if !ValidUpstreamAlias(alias) || !ValidUpstreamAlias(newAlias) {
		return UpstreamGroupView{}, fmt.Errorf("%w: 别名须匹配 ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$（<=63）", ErrUpstreamConfigInvalid)
	}
	if alias == newAlias {
		return UpstreamGroupView{}, fmt.Errorf("%w: 新别名与源别名相同", ErrUpstreamConfigInvalid)
	}
	fields, err := s.readSecretFields(ctx)
	if err != nil {
		return UpstreamGroupView{}, err
	}
	rawBase, hasBase := fields[PresetBaseURLKey(alias)]
	rawKey, hasKey := fields[PresetAPIKeyKey(alias)]
	if !hasBase || !hasKey || strings.TrimSpace(string(rawBase)) == "" || strings.TrimSpace(string(rawKey)) == "" {
		return UpstreamGroupView{}, fmt.Errorf("%w: %s", ErrUpstreamAliasNotFound, alias)
	}
	if _, ok := fields[PresetBaseURLKey(newAlias)]; ok {
		return UpstreamGroupView{}, fmt.Errorf("%w: 目标别名 %q 已存在", ErrUpstreamGroupConflict, newAlias)
	}
	if _, ok := fields[PresetAPIKeyKey(newAlias)]; ok {
		return UpstreamGroupView{}, fmt.Errorf("%w: 目标别名 %q 已存在", ErrUpstreamGroupConflict, newAlias)
	}
	patchCtx, cancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
	defer cancel()
	if _, err := s.secret.Patch(patchCtx, map[string][]byte{
		PresetBaseURLKey(newAlias): rawBase,
		PresetAPIKeyKey(newAlias):  rawKey,
	}, []string{PresetBaseURLKey(alias), PresetAPIKeyKey(alias)}); err != nil {
		return UpstreamGroupView{}, fmt.Errorf("改名预置上游组: %w", err)
	}
	return upstreamGroupView(map[string][]byte{
		PresetBaseURLKey(newAlias): rawBase,
		PresetAPIKeyKey(newAlias):  rawKey,
	}, newAlias), nil
}
