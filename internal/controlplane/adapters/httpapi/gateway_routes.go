package httpapi

// 网关集成面（HTTP 边界）：配置读写 / 健康与探测 / 模型名单 / 预置上游组（切换、
// 建删改名与引用编排）。与 server.go 的 Container / Session 面并列——依赖经 Server
// 注入（gateway / store），不持有额外状态。#156 拆分：新端点让 server.go
// 越过 1000 行，按职责边界（网关面 vs 容器面）切开，便于单独阅读与测试。

import (
	"context"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/gatewayclient"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// ---- Gateway ----

type GatewayProtocolOverview struct {
	Config      gatewayclient.ConfigView `json:"config"`
	ActiveAlias *string                  `json:"activeAlias"`
}

type GatewayOverview struct {
	Groups    []gatewayclient.UpstreamGroupView  `json:"groups"`
	Protocols map[string]GatewayProtocolOverview `json:"protocols"`
}

var gatewayOverviewProtocols = [3]string{"responses", "chat", "messages"}

func (s *Server) handleGatewayOverview(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var (
		configs   [3]gatewayclient.ConfigView
		upstreams [3]gatewayclient.UpstreamsView
		firstErr  error
		firstOp   string
		isReadErr bool
		errOnce   sync.Once
		wg        sync.WaitGroup
	)
	recordErr := func(op string, upstreamRead bool, err error) {
		errOnce.Do(func() {
			firstErr = err
			firstOp = op
			isReadErr = upstreamRead
			cancel()
		})
	}
	for i, proto := range gatewayOverviewProtocols {
		wg.Add(2)
		go func(idx int, protocol string) {
			defer wg.Done()
			view, err := gw.GetProtocolConfig(ctx, protocol)
			if err != nil {
				recordErr("get gateway overview config", false, err)
				return
			}
			configs[idx] = view
		}(i, proto)
		go func(idx int, protocol string) {
			defer wg.Done()
			view, err := gw.ListProtocolUpstreams(ctx, protocol)
			if err != nil {
				recordErr("list gateway overview upstreams", true, err)
				return
			}
			upstreams[idx] = view
		}(i, proto)
	}
	wg.Wait()
	if firstErr != nil {
		if isReadErr {
			s.logUpstreamReadError(firstOp, firstErr)
		} else {
			s.logGatewayError(firstOp, firstErr)
		}
		writeMappedAPIError(w, firstErr)
		return
	}
	groups := upstreams[0].Groups
	if groups == nil {
		groups = []gatewayclient.UpstreamGroupView{}
	}
	protocols := make(map[string]GatewayProtocolOverview, len(gatewayOverviewProtocols))
	for i, proto := range gatewayOverviewProtocols {
		protocols[proto] = GatewayProtocolOverview{
			Config:      configs[i],
			ActiveAlias: upstreams[i].ActiveAlias,
		}
	}
	writeJSON(w, http.StatusOK, GatewayOverview{
		Groups:    groups,
		Protocols: protocols,
	})
}

func (s *Server) gatewayClientOrError(w http.ResponseWriter) (gatewayclient.Client, bool) {
	if s.gateway == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "gateway integration is unavailable")
		return nil, false
	}
	return s.gateway, true
}

// 旧端点与按协议端点（ADR 0021 §4）在路由注册时就是两组 handler：旧端点只调网关
// /admin/config、/admin/upstreams（= responses 槽），协议端点只调 /admin/protocols/{protocol}/*，
// 二者互不回落。共享部分只有请求校验、错误映射与审计。
func (s *Server) handleGatewayConfig(w http.ResponseWriter, r *http.Request) {
	s.serveGatewayConfig(w, func(gw gatewayclient.Client) (gatewayclient.ConfigView, error) {
		return gw.GetConfig(r.Context())
	})
}

func (s *Server) handleGatewayProtocolConfig(w http.ResponseWriter, r *http.Request) {
	protocol := r.PathValue("protocol")
	s.serveGatewayConfig(w, func(gw gatewayclient.Client) (gatewayclient.ConfigView, error) {
		return gw.GetProtocolConfig(r.Context(), protocol)
	})
}

func (s *Server) serveGatewayConfig(w http.ResponseWriter, get func(gatewayclient.Client) (gatewayclient.ConfigView, error)) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	view, err := get(gw)
	if err != nil {
		s.logGatewayError("get gateway config", err)
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGatewayProtocolConfigUpdate(w http.ResponseWriter, r *http.Request) {
	protocol := r.PathValue("protocol")
	s.serveGatewayConfigUpdate(w, r, protocol, func(gw gatewayclient.Client, req gatewayclient.ConfigUpdate) (gatewayclient.ConfigView, error) {
		return gw.UpdateProtocolConfig(r.Context(), protocol, req)
	})
}

func (s *Server) serveGatewayConfigUpdate(w http.ResponseWriter, r *http.Request, protocol string, update func(gatewayclient.Client, gatewayclient.ConfigUpdate) (gatewayclient.ConfigView, error)) {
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
	view, err := update(gw, req)
	if err != nil {
		s.logGatewayError("update gateway config", err)
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "gateway.config.update", "gateway", map[string]any{
		"protocol":    protocol,
		"generation":  view.Generation,
		"fingerprint": view.APIKey.Fingerprint,
		"upstream":    safeGatewayHost(view.UpstreamBaseURL),
	})
	writeJSON(w, http.StatusOK, view)
}

// Groups and activeAlias are gateway-owned; CP never interprets credential keys.
func (s *Server) handleGatewayUpstreams(w http.ResponseWriter, r *http.Request) {
	s.serveGatewayUpstreams(w, func(gw gatewayclient.Client) (gatewayclient.UpstreamsView, error) {
		return gw.ListUpstreams(r.Context())
	})
}

func (s *Server) handleGatewayProtocolUpstreams(w http.ResponseWriter, r *http.Request) {
	protocol := r.PathValue("protocol")
	s.serveGatewayUpstreams(w, func(gw gatewayclient.Client) (gatewayclient.UpstreamsView, error) {
		return gw.ListProtocolUpstreams(r.Context(), protocol)
	})
}

func (s *Server) serveGatewayUpstreams(w http.ResponseWriter, list func(gatewayclient.Client) (gatewayclient.UpstreamsView, error)) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	view, err := list(gw)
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

func (s *Server) handleGatewayProtocolUpstreamActivate(w http.ResponseWriter, r *http.Request) {
	protocol := r.PathValue("protocol")
	s.serveGatewayUpstreamActivate(w, r, protocol, func(gw gatewayclient.Client, alias string) (gatewayclient.ConfigView, error) {
		return gw.ActivateProtocolUpstream(r.Context(), protocol, alias)
	})
}

func (s *Server) serveGatewayUpstreamActivate(w http.ResponseWriter, r *http.Request, protocol string, activate func(gatewayclient.Client, string) (gatewayclient.ConfigView, error)) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	alias := r.PathValue("alias")
	if !agentconfig.IsValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "alias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	view, err := activate(gw, alias)
	if err != nil {
		s.logGatewayError("activate gateway upstream", err)
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "gateway.upstream.activate", "gateway", map[string]any{
		"protocol":    protocol,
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

// Preset values are forwarded to the gateway, never persisted or echoed by CP.
func (s *Server) handleWriteGatewayUpstreamGroup(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	alias := r.PathValue("alias")
	if !agentconfig.IsValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "alias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	var req gatewayclient.UpstreamGroupUpdate
	if err := decodeLimitedJSON(w, r, &req, gatewayclient.MaxConfigBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid upstream group request")
		return
	}
	if r.Method == http.MethodPost && (req.BaseURL == nil || req.APIKey == nil) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "baseURL and apiKey are both required")
		return
	}
	var view gatewayclient.UpstreamGroupView
	var err error
	status := http.StatusOK
	action := "gateway.upstream.update"
	if r.Method == http.MethodPost {
		view, err = gw.CreateUpstreamGroup(r.Context(), alias, *req.BaseURL, *req.APIKey)
		status = http.StatusCreated
		action = "gateway.upstream.create"
	} else {
		view, err = gw.UpdateUpstreamGroup(r.Context(), alias, req)
	}
	if err != nil {
		s.logGatewayError("write gateway upstream group", err)
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), action, "gateway", map[string]any{
		"alias":       view.Alias,
		"fingerprint": view.KeyFingerprint,
		"upstream":    safeGatewayHost(view.BaseURL),
	})
	writeJSON(w, status, view)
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
	if !agentconfig.IsValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "alias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	if refs, err := s.codexConfig.References(r.Context(), alias); err != nil {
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
	if !agentconfig.IsValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "alias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	var req gatewayclient.UpstreamGroupRename
	if err := decodeLimitedJSON(w, r, &req, gatewayclient.MaxConfigBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid upstream rename request")
		return
	}
	if !agentconfig.IsValidUpstreamAlias(req.NewAlias) {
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
	rebound, failed := s.codexConfig.RebindReferences(r.Context(), alias, req.NewAlias)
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

func safeGatewayHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}
