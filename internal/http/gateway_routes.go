package http

// 网关集成面（HTTP 边界）：配置读写 / 健康与探测 / 模型名单 / 预置上游组（切换、
// 建删改名与引用编排）。与 server.go 的 Container / Session 面并列——依赖经 Server
// 注入（gateway / store），不持有额外状态。#156 拆分：新端点让 server.go
// 越过 1000 行，按职责边界（网关面 vs 容器面）切开，便于单独阅读与测试。

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/lorelum/agent-platform/internal/gatewayclient"
	"github.com/lorelum/agent-platform/internal/storage"
)

// ---- Gateway ----

func (s *Server) gatewayClientOrError(w http.ResponseWriter) (gatewayclient.Client, bool) {
	if s.gateway == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "gateway integration is unavailable")
		return nil, false
	}
	return s.gateway, true
}

// 无 {protocol} 路径段的旧端点只代表 responses 槽并继续调用网关 /admin/config；
// 按协议端点（ADR 0021 §4）调用 /admin/protocols/{protocol}/*，二者互不回落。
func (s *Server) handleGatewayConfig(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	var view gatewayclient.ConfigView
	var err error
	if protocol := r.PathValue("protocol"); protocol != "" {
		view, err = gw.GetProtocolConfig(r.Context(), protocol)
	} else {
		view, err = gw.GetConfig(r.Context())
	}
	if err != nil {
		s.logGatewayError("get gateway config", err)
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGatewayConfigUpdate(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	var req gatewayclient.ConfigUpdate
	if err := decodeLimitedJSON(w, r, &req, gatewayclient.MaxConfigBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid gateway config request")
		return
	}
	if (req.UpstreamBaseURL != nil && *req.UpstreamBaseURL == "") || (req.APIKey != nil && *req.APIKey == "") {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "gateway config values must not be empty")
		return
	}
	var view gatewayclient.ConfigView
	var err error
	protocol := r.PathValue("protocol")
	if protocol != "" {
		view, err = gw.UpdateProtocolConfig(r.Context(), protocol, req)
	} else {
		view, err = gw.UpdateConfig(r.Context(), req)
	}
	if err != nil {
		s.logGatewayError("update gateway config", err)
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "gateway.config.update", "gateway", map[string]any{
		"protocol":    auditProtocol(protocol),
		"generation":  view.Generation,
		"fingerprint": view.APIKey.Fingerprint,
		"upstream":    safeGatewayHost(view.UpstreamBaseURL),
	})
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGatewayHealth(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	result, err := gw.GetHealth(r.Context())
	if err != nil {
		s.logGatewayError("get gateway health", err)
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, result.StatusCode, result.View)
}

func (s *Server) handleGatewayProbe(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	result, err := gw.Probe(r.Context())
	if err != nil {
		s.logGatewayError("probe gateway", err)
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, result.StatusCode, result.View)
}

func (s *Server) handleGatewayModels(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	raw, err := gw.ListModels(r.Context())
	if err != nil {
		s.logGatewayError("list gateway models", err)
		writeMappedAPIError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// Groups and activeAlias are gateway-owned; CP never interprets credential keys.
// 无 {protocol} 段 = responses 槽（旧网关兼容）；有则读该协议槽的生效组（ADR 0021）。
func (s *Server) handleGatewayUpstreams(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	var view gatewayclient.UpstreamsView
	var err error
	if protocol := r.PathValue("protocol"); protocol != "" {
		view, err = gw.ListProtocolUpstreams(r.Context(), protocol)
	} else {
		view, err = gw.ListUpstreams(r.Context())
	}
	if err != nil {
		s.logUpstreamReadError("list gateway upstreams", err)
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// New reads never log raw dependency errors/URLs or remote message text.
func (s *Server) logUpstreamReadError(operation string, err error) {
	if s.logger != nil {
		status, code, _ := classifyAPIError(err)
		s.logger.Error(operation, "status", status, "code", code)
	}
}

// handleGatewayUpstreamActivate 切换预置上游组：只把别名转发给网关管理面，
// 凭据拷贝在网关进程内完成（key 不经过控制面内存，ADR 0010）。
func (s *Server) handleGatewayUpstreamActivate(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	alias := r.PathValue("alias")
	if !storage.IsValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "alias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	var view gatewayclient.ConfigView
	var err error
	protocol := r.PathValue("protocol")
	if protocol != "" {
		view, err = gw.ActivateProtocolUpstream(r.Context(), protocol, alias)
	} else {
		view, err = gw.ActivateUpstream(r.Context(), alias)
	}
	if err != nil {
		s.logGatewayError("activate gateway upstream", err)
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "gateway.upstream.activate", "gateway", map[string]any{
		"protocol":    auditProtocol(protocol),
		"alias":       alias,
		"generation":  view.Generation,
		"fingerprint": view.APIKey.Fingerprint,
		"upstream":    safeGatewayHost(view.UpstreamBaseURL),
	})
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) logGatewayError(operation string, err error) {
	if s.logger != nil {
		s.logger.Error(operation, "err", err)
	}
}

// auditProtocol：旧端点写的是 responses 槽。
func auditProtocol(protocol string) string {
	if protocol == "" {
		return "responses"
	}
	return protocol
}

// handlePutGatewayUpstreamGroup 建/整体替换一个预置上游组（#156）：值经本层转发给
// 网关管理面写 Secret 的预置组键——与手输上游 PUT /v1/gateway/config 同一条信任边界
// （明文只过转发，控制面不落库、不回显；日志与审计只写 baseURL 与指纹）。
func (s *Server) handlePutGatewayUpstreamGroup(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	alias := r.PathValue("alias")
	if !storage.IsValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "alias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	var req gatewayclient.UpstreamGroupPut
	if err := decodeLimitedJSON(w, r, &req, gatewayclient.MaxConfigBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid upstream group request")
		return
	}
	if req.BaseURL == "" || req.APIKey == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "baseURL and apiKey are both required")
		return
	}
	view, err := gw.PutUpstreamGroup(r.Context(), alias, req.BaseURL, req.APIKey)
	if err != nil {
		s.logGatewayError("put gateway upstream group", err)
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "gateway.upstream.put", "gateway", map[string]any{
		"alias":       view.Alias,
		"fingerprint": view.KeyFingerprint,
		"upstream":    safeGatewayHost(view.BaseURL),
	})
	writeJSON(w, http.StatusOK, view)
}

// handleDeleteGatewayUpstreamGroup 删除一个预置上游组（#156）。引用守卫在本层做
// （只有控制面知道 profile 引用）：仍有 profile 指向该别名 → 409 点名，先重绑再删。
// 删除不触碰生效槽——运行中的上游不受影响，只让生效组判定变为「无匹配组」。
func (s *Server) handleDeleteGatewayUpstreamGroup(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	alias := r.PathValue("alias")
	if !storage.IsValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "alias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	if refs, err := s.profilesReferencing(r.Context(), alias); err != nil {
		writeMappedAPIError(w, err)
		return
	} else if len(refs) > 0 {
		writeAPIError(w, http.StatusConflict, "CONFLICT", "preset upstream group is still referenced by catalog profiles: "+strings.Join(refs, ", "))
		return
	}
	existed, err := gw.DeleteUpstreamGroup(r.Context(), alias)
	if err != nil {
		s.logGatewayError("delete gateway upstream group", err)
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "gateway.upstream.delete", "gateway", map[string]any{
		"alias":   alias,
		"existed": existed,
	})
	writeJSON(w, http.StatusOK, map[string]any{"alias": alias, "existed": existed})
}

// handleRenameGatewayUpstream 改预置组别名（#156）：网关先在单次写入内改键名（只改名
// 不改值、不碰生效槽；生效组判定按值全等会自动跟到新名），随后本层把引用旧名的
// profile 重绑到新名——跨存储无法真原子，失败逐条列出不回滚（键名已改，回滚只会
// 制造二次悬空引用）。
func (s *Server) handleRenameGatewayUpstream(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	alias := r.PathValue("alias")
	if !storage.IsValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "alias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	var req gatewayclient.UpstreamGroupRename
	if err := decodeLimitedJSON(w, r, &req, gatewayclient.MaxConfigBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid upstream rename request")
		return
	}
	if !storage.IsValidUpstreamAlias(req.NewAlias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "newAlias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	if req.NewAlias == alias {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "newAlias must differ from alias")
		return
	}
	view, err := gw.RenameUpstreamGroup(r.Context(), alias, req.NewAlias)
	if err != nil {
		s.logGatewayError("rename gateway upstream group", err)
		writeMappedAPIError(w, err)
		return
	}
	rebound, failed := s.rebindProfileAlias(r.Context(), alias, req.NewAlias)
	s.recordAudit(r.Context(), "gateway.upstream.rename", "gateway", map[string]any{
		"alias":    alias,
		"newAlias": req.NewAlias,
		"rebound":  len(rebound),
		"failed":   len(failed),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"group":   view,
		"rebound": rebound,
		"failed":  failed,
	})
}

// profilesReferencing 返回 upstreamAlias 指向该别名的 profile id（升序）。
func (s *Server) profilesReferencing(ctx context.Context, alias string) ([]string, error) {
	if s.store == nil {
		return nil, nil
	}
	profiles, err := s.store.ListCatalogProfiles(ctx)
	if err != nil {
		return nil, err
	}
	refs := make([]string, 0)
	for _, p := range profiles {
		if p.UpstreamAlias == alias {
			refs = append(refs, p.ID)
		}
	}
	return refs, nil
}

// rebindProfileAlias 把引用 from 的 profile 改绑到 to（改名编排的第二段）。返回
// 已重绑与失败清单；失败不回滚（键名已改，回滚只会制造二次悬空引用）。
func (s *Server) rebindProfileAlias(ctx context.Context, from, to string) ([]string, []map[string]string) {
	rebound := []string{}
	failed := []map[string]string{}
	if s.store == nil {
		return rebound, failed
	}
	profiles, err := s.store.ListCatalogProfiles(ctx)
	if err != nil {
		return rebound, []map[string]string{{"profileId": "*", "reason": "list catalog profiles failed"}}
	}
	for _, p := range profiles {
		if p.UpstreamAlias != from {
			continue
		}
		next := p
		next.UpstreamAlias = to
		if err := s.store.UpdateCatalogProfile(ctx, p.ID, &next); err != nil {
			failed = append(failed, map[string]string{"profileId": p.ID, "reason": "update catalog profile failed"})
			continue
		}
		rebound = append(rebound, p.ID)
	}
	return rebound, failed
}

func safeGatewayHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}
