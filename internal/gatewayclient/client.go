// Package gatewayclient 是 control-plane 到 llm-gateway 的窄适配边界。
//
// 它只允许调用固定的 admin/data 路径，并负责超时、响应大小和脱敏错误处理。
package gatewayclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	DefaultAdminURL    = "http://gateway-admin-v2:8081"
	DefaultDataURL     = "http://gateway:8080"
	MaxConfigBodyBytes = 64 << 10
	maxResponseBytes   = 1 << 20
)

var ErrNotConfigured = errors.New("gateway: admin token is not configured")

// Error 表示 Gateway 依赖调用失败。Status 是对外映射的建议 HTTP 状态。
//
// Detail 是网关错误报文的可读原因（`{"error":{"message":…}}` 里的 message，截断后保存）：
// 网关的报错文案固定成句、只含别名与原因（`writeError`/`writeUpstreamGroupError` 从不拼凭据值），
// 所以按需透传不会把 key 带进错误链；原始 body 仍不入结构体（只留这一条解析后的字符串）。
type Error struct {
	Operation string
	Code      string // 仅新读取路径：经精确status+code验证的受控分类
	Status    int
	Remote    int
	Detail    string
	Err       error
}

func (e *Error) Error() string {
	if e == nil {
		return "gateway request failed"
	}
	base := fmt.Sprintf("gateway %s failed", e.Operation)
	switch {
	case e.Err != nil:
		base = fmt.Sprintf("gateway %s: %v", e.Operation, e.Err)
	case e.Remote != 0:
		base = fmt.Sprintf("gateway %s: remote status %d", e.Operation, e.Remote)
	}
	if e.Detail != "" {
		return base + ": " + e.Detail
	}
	return base
}
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ConfigUpdate 与 gateway.yaml 的管理面 PUT 语义一致：nil 表示缺省/null，不修改。
type ConfigUpdate struct {
	UpstreamBaseURL *string `json:"upstreamBaseURL,omitempty"`
	APIKey          *string `json:"apiKey,omitempty"`
}

type APIKeyView struct {
	Configured  bool    `json:"configured"`
	Fingerprint *string `json:"fingerprint"`
}

type Persistence struct {
	Status          string  `json:"status"`
	ResourceVersion *string `json:"resourceVersion"`
	LastError       *string `json:"lastError"`
}

type Confirmation struct {
	Semantics       string `json:"semantics"`
	ResourceVersion string `json:"resourceVersion"`
}

type ConfigView struct {
	Confirmation    *Confirmation `json:"confirmation,omitempty"`
	UpstreamBaseURL string        `json:"upstreamBaseURL"`
	APIKey          APIKeyView    `json:"apiKey"`
	Generation      uint64        `json:"generation"`
	LoadedAt        time.Time     `json:"loadedAt"`
	Persistence     Persistence   `json:"persistence"`
}

// UpstreamGroupView 是网关管理面 PUT/DELETE/rename 的预置组视图（#156）。
type UpstreamGroupView struct {
	Alias          string `json:"alias"`
	BaseURL        string `json:"baseURL"`
	KeyFingerprint string `json:"keyFingerprint"`
}

// UpstreamGroupPut 是两个字段都必填的整体替换体（不是字段级合并）。
type UpstreamGroupPut struct {
	BaseURL string `json:"baseURL"`
	APIKey  string `json:"apiKey"`
}

// UpstreamGroupRename 只改名，不改值。
type UpstreamGroupRename struct {
	NewAlias string `json:"newAlias"`
}

// UpstreamAliasResult 是删除结果：existed=false 表示该组此前不存在（幂等）。
type UpstreamAliasResult struct {
	Alias   string `json:"alias"`
	Existed bool   `json:"existed"`
}

type HealthView struct {
	Status           string    `json:"status"`
	CheckedAt        time.Time `json:"checkedAt"`
	Cached           bool      `json:"cached"`
	ConfigGeneration uint64    `json:"configGeneration"`
	Detail           *string   `json:"detail"`
}

type HealthResult struct {
	View       HealthView
	StatusCode int
}

// Client 是 HTTP 层需要的最小 Gateway 能力。
type Client interface {
	ListUpstreams(context.Context) (UpstreamsView, error)
	FetchUpstreamModels(context.Context, string, string) (UpstreamModelList, error)
	GetConfig(context.Context) (ConfigView, error)
	UpdateConfig(context.Context, ConfigUpdate) (ConfigView, error)
	// ActivateUpstream 切换到一个预置上游组（ADR 0010）：只传别名，凭据拷贝在
	// 网关进程内完成（key 不经过控制面）；别名未定义时网关返回 404。
	ActivateUpstream(context.Context, string) (ConfigView, error)
	// 按协议槽（ADR 0021 §4）读取/写入/激活：responses|chat|messages。旧网关对这些
	// 端点返回 404，映射为 gateway_capability_unsupported，绝不回落写 /admin/config。
	GetProtocolConfig(context.Context, string) (ConfigView, error)
	ListProtocolUpstreams(context.Context, string) (UpstreamsView, error)
	UpdateProtocolConfig(context.Context, string, ConfigUpdate) (ConfigView, error)
	ActivateProtocolUpstream(context.Context, string, string) (ConfigView, error)
	// PutUpstreamGroup / DeleteUpstreamGroup / RenameUpstreamGroup 维护预置组本身
	// （#156）：值经控制面转发、由网关写 Secret；改名在网关内一次写入内改键名。
	PutUpstreamGroup(context.Context, string, string, string) (UpstreamGroupView, error)
	DeleteUpstreamGroup(context.Context, string) (bool, error)
	RenameUpstreamGroup(context.Context, string, string) (UpstreamGroupView, error)
	GetHealth(context.Context) (HealthResult, error)
	Probe(context.Context) (HealthResult, error)
	ListModels(context.Context) (json.RawMessage, error)
}

// HTTPClient 只保存地址和 admin token 引用，不把 token 写入请求错误。
type HTTPClient struct {
	adminURL   *url.URL
	dataURL    *url.URL
	token      string
	http       *http.Client
	configured bool
}

func NewHTTPClient(adminURL, dataURL, token string, hc *http.Client) (*HTTPClient, error) {
	admin, err := parseBaseURL(adminURL)
	if err != nil {
		return nil, fmt.Errorf("gateway admin URL: %w", err)
	}
	data, err := parseBaseURL(dataURL)
	if err != nil {
		return nil, fmt.Errorf("gateway data URL: %w", err)
	}
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	return &HTTPClient{adminURL: admin, dataURL: data, token: token, http: hc, configured: token != ""}, nil
}

func parseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("invalid URL %q", raw)
	}
	return u, nil
}

func (c *HTTPClient) adminRequest(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	if !c.configured {
		return nil, &Error{Operation: path, Status: http.StatusServiceUnavailable, Err: ErrNotConfigured}
	}
	return c.do(ctx, c.adminURL, method, path, body, true)
}

func (c *HTTPClient) dataRequest(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	return c.do(ctx, c.dataURL, method, path, body, false)
}

// newRequest owns URL construction and credentials for both existing calls and upstream reads.
func (c *HTTPClient) newRequest(ctx context.Context, base *url.URL, method, requestPath string, body io.Reader, admin bool) (*http.Request, error) {
	u := *base
	u.Path = strings.TrimRight(base.Path, "/") + requestPath
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, &Error{Operation: requestPath, Status: http.StatusBadGateway, Err: err}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if admin {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return req, nil
}

func (c *HTTPClient) do(ctx context.Context, base *url.URL, method, requestPath string, body io.Reader, admin bool) (*http.Response, error) {
	req, err := c.newRequest(ctx, base, method, requestPath, body, admin)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		status := http.StatusBadGateway
		if ctx.Err() != nil || IsNetTimeout(err) {
			status = http.StatusGatewayTimeout
		}
		return nil, &Error{Operation: requestPath, Status: status, Err: err}
	}
	return resp, nil
}

func IsNetTimeout(err error) bool { var ne net.Error; return errors.As(err, &ne) && ne.Timeout() }

func (c *HTTPClient) GetConfig(ctx context.Context) (ConfigView, error) {
	resp, err := c.adminRequest(ctx, http.MethodGet, "/admin/config", nil)
	if err != nil {
		return ConfigView{}, err
	}
	return decodeJSONResponse[ConfigView](resp, "/admin/config")
}

func (c *HTTPClient) UpdateConfig(ctx context.Context, update ConfigUpdate) (ConfigView, error) {
	return c.updateConfig(ctx, "/admin/config", update)
}

func (c *HTTPClient) updateConfig(ctx context.Context, path string, update ConfigUpdate) (ConfigView, error) {
	raw, err := json.Marshal(update)
	if err != nil {
		return ConfigView{}, fmt.Errorf("encode gateway config: %w", err)
	}
	if len(raw) > MaxConfigBodyBytes {
		return ConfigView{}, &Error{Operation: path, Status: http.StatusBadRequest, Err: errors.New("request body too large")}
	}
	return c.writeConfig(ctx, path, http.MethodPut, path, strings.NewReader(string(raw)))
}

// ActivateUpstream 调用管理面 POST /admin/upstreams/{alias}/activate。
// 别名形状在 CP 侧已校验；此处只做路径拼接（不做转义/规范化，拒非法形状）。
func (c *HTTPClient) ActivateUpstream(ctx context.Context, alias string) (ConfigView, error) {
	if !validAlias(alias) {
		return ConfigView{}, &Error{Operation: "/admin/upstreams/{alias}/activate", Status: http.StatusBadRequest, Err: errors.New("invalid upstream alias")}
	}
	path := "/admin/upstreams/" + alias + "/activate"
	return c.writeConfig(ctx, "/admin/config", http.MethodPost, path, nil)
}

// protocolPath 只接受网关的三个协议组（ADR 0021 §1）。
func protocolPath(protocol string) (string, error) {
	switch protocol {
	case "responses", "chat", "messages":
		return "/admin/protocols/" + protocol, nil
	}
	return "", &Error{Operation: "/admin/protocols/{protocol}", Status: http.StatusBadRequest, Err: errors.New("invalid gateway protocol")}
}

func (c *HTTPClient) GetProtocolConfig(ctx context.Context, protocol string) (ConfigView, error) {
	base, err := protocolPath(protocol)
	if err != nil {
		return ConfigView{}, err
	}
	resp, err := c.adminRequest(ctx, http.MethodGet, base+"/config", nil)
	if err != nil {
		return ConfigView{}, err
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return ConfigView{}, capabilityUnsupported(base + "/config")
	}
	return decodeJSONResponse[ConfigView](resp, base+"/config")
}

func (c *HTTPClient) UpdateProtocolConfig(ctx context.Context, protocol string, update ConfigUpdate) (ConfigView, error) {
	base, err := protocolPath(protocol)
	if err != nil {
		return ConfigView{}, err
	}
	return c.updateConfig(ctx, base+"/config", update)
}

func (c *HTTPClient) ActivateProtocolUpstream(ctx context.Context, protocol, alias string) (ConfigView, error) {
	base, err := protocolPath(protocol)
	if err != nil {
		return ConfigView{}, err
	}
	if !validAlias(alias) {
		return ConfigView{}, &Error{Operation: base + "/upstreams/{alias}/activate", Status: http.StatusBadRequest, Err: errors.New("invalid upstream alias")}
	}
	return c.writeConfig(ctx, base+"/config", http.MethodPost, base+"/upstreams/"+alias+"/activate", nil)
}

// PutUpstreamGroup 调用管理面 PUT /admin/upstreams/{alias}（#156）：建/整体替换一组。
// 值经控制面转发到网关，由网关写入 Secret 的预置组键（CP 不落库、不回显）。
func (c *HTTPClient) PutUpstreamGroup(ctx context.Context, alias, baseURL, apiKey string) (UpstreamGroupView, error) {
	op := "/admin/upstreams/{alias}"
	if !validAlias(alias) {
		return UpstreamGroupView{}, &Error{Operation: op, Status: http.StatusBadRequest, Err: errors.New("invalid upstream alias")}
	}
	raw, err := json.Marshal(UpstreamGroupPut{BaseURL: baseURL, APIKey: apiKey})
	if err != nil {
		return UpstreamGroupView{}, fmt.Errorf("encode upstream group: %w", err)
	}
	resp, err := c.adminRequest(ctx, http.MethodPut, "/admin/upstreams/"+alias, strings.NewReader(string(raw)))
	if err != nil {
		return UpstreamGroupView{}, err
	}
	return decodeJSONResponse[UpstreamGroupView](resp, op)
}

// DeleteUpstreamGroup 调用管理面 DELETE /admin/upstreams/{alias}（#156）：删该组两键。
// existed=false 表示该组此前不存在（幂等）。
func (c *HTTPClient) DeleteUpstreamGroup(ctx context.Context, alias string) (bool, error) {
	op := "/admin/upstreams/{alias}"
	if !validAlias(alias) {
		return false, &Error{Operation: op, Status: http.StatusBadRequest, Err: errors.New("invalid upstream alias")}
	}
	resp, err := c.adminRequest(ctx, http.MethodDelete, "/admin/upstreams/"+alias, nil)
	if err != nil {
		return false, err
	}
	view, decErr := decodeJSONResponse[UpstreamAliasResult](resp, op)
	if decErr != nil {
		return false, decErr
	}
	return view.Existed, nil
}

// RenameUpstreamGroup 调用管理面 POST /admin/upstreams/{alias}/rename（#156）：
// 网关在单次写入内改键名（只改名、不改值、不碰生效槽）。
func (c *HTTPClient) RenameUpstreamGroup(ctx context.Context, alias, newAlias string) (UpstreamGroupView, error) {
	op := "/admin/upstreams/{alias}/rename"
	if !validAlias(alias) || !validAlias(newAlias) {
		return UpstreamGroupView{}, &Error{Operation: op, Status: http.StatusBadRequest, Err: errors.New("invalid upstream alias")}
	}
	raw, err := json.Marshal(UpstreamGroupRename{NewAlias: newAlias})
	if err != nil {
		return UpstreamGroupView{}, fmt.Errorf("encode upstream rename: %w", err)
	}
	resp, err := c.adminRequest(ctx, http.MethodPost, "/admin/upstreams/"+alias+"/rename", strings.NewReader(string(raw)))
	if err != nil {
		return UpstreamGroupView{}, err
	}
	return decodeJSONResponse[UpstreamGroupView](resp, op)
}

// validAlias 与网关侧 ValidUpstreamAlias / storage 侧同规则（ADR 0010）。
func validAlias(alias string) bool {
	if alias == "" || len(alias) > 63 {
		return false
	}
	for i := 0; i < len(alias); i++ {
		ch := alias[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9':
		case ch == '-':
			if i == 0 || i == len(alias)-1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (c *HTTPClient) GetHealth(ctx context.Context) (HealthResult, error) {
	return c.healthRequest(ctx, http.MethodGet, "/admin/health")
}
func (c *HTTPClient) Probe(ctx context.Context) (HealthResult, error) {
	return c.healthRequest(ctx, http.MethodPost, "/admin/probe")
}
func (c *HTTPClient) healthRequest(ctx context.Context, method, path string) (HealthResult, error) {
	resp, err := c.adminRequest(ctx, method, path, nil)
	if err != nil {
		return HealthResult{}, err
	}
	view, decodeErr := decodeHealth(resp, path)
	if decodeErr != nil {
		return HealthResult{}, decodeErr
	}
	return HealthResult{View: view, StatusCode: resp.StatusCode}, nil
}

func (c *HTTPClient) ListModels(ctx context.Context) (json.RawMessage, error) {
	resp, err := c.dataRequest(ctx, http.MethodGet, "/v1/models", nil)
	if err != nil {
		return nil, err
	}
	return decodeRawJSONResponse(resp, "/v1/models")
}

func decodeHealth(resp *http.Response, op string) (HealthView, error) {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		return HealthView{}, remoteStatus(op, resp.StatusCode)
	}
	var view HealthView
	if err := decodeLimited(resp.Body, &view); err != nil {
		return HealthView{}, badResponse(op, err)
	}
	return view, nil
}

func decodeJSONResponse[T any](resp *http.Response, op string) (T, error) {
	var out T
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := remoteStatus(op, resp.StatusCode)
		if gatewayErr, ok := err.(*Error); ok {
			gatewayErr.Detail = remoteStatusDetail(resp.StatusCode, resp.Body)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		return out, err
	}
	if err := decodeLimited(resp.Body, &out); err != nil {
		return out, badResponse(op, err)
	}
	return out, nil
}

// readRemoteDetail 从网关管理面错误体里取可读原因（`{"code":…,"message":…}` 的 message）。
// 形状真源 = internal/gateway 的 writeError（扁平两键，**没有** CP 那种 {"error":{…}} 信封；
// live 教训：按信封解析会静默拿到空串，界面上仍只有通用文案）。解析失败或 message 为空返回
// 空串——诊断信息的缺失绝不该让错误映射本身失败。#156 验收反馈：组操作的 409（整对值重复/
// 改名撞名）要点名冲突组，而点名只存在于网关报文里。
func readRemoteDetail(body io.Reader) string {
	raw, err := io.ReadAll(io.LimitReader(body, 4<<10))
	if err != nil {
		return ""
	}
	var payload struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return ""
	}
	return truncateRunes(strings.TrimSpace(payload.Message), 300)
}

// remoteStatusDetail 只在「透传」的状态上取远端报文（与 remoteStatus 的 switch 同集合）：
// 塌缩成 502 的状态一律不读 body——那类故障调用方不该据远端细节行事，报文也不该进错误链。
// 透传的 400/404/409 才是有语义、界面上要展示原因的那几种（#156 的 409 点名冲突组）。
func remoteStatusDetail(status int, body io.Reader) string {
	switch status {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict:
		return readRemoteDetail(body)
	}
	return ""
}

// truncateRunes 按字符（非字节）截断，避免把多字节字符切成半个。
func truncateRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "…"
}

func decodeRawJSONResponse(resp *http.Response, op string) (json.RawMessage, error) {
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		return nil, remoteStatus(op, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, badResponse(op, err)
	}
	if int64(len(raw)) > maxResponseBytes {
		return nil, badResponse(op, errors.New("response body too large"))
	}
	if !json.Valid(raw) {
		return nil, badResponse(op, errors.New("response is not JSON"))
	}
	return json.RawMessage(raw), nil
}

func decodeLimited(r io.Reader, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r, maxResponseBytes+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("response contains multiple JSON values")
	}
	return nil
}

// remoteStatus 把网关非 2xx 响应翻译为对外映射建议（Error.Status）。
// 只透传「语义明确且调用方需要区分」的状态：#152 教训——一律塌缩 502 会让
// http 层声明的 400/404 分支永远不可达（openapi 的 404 契约随之失守）。
//
//	400：请求/配置非法，调用方要能区分「我发错了」与「网关坏了」
//	404：请求的目标不存在（当前只有「预置上游组未定义」一种，ADR 0010）
//
// 其余保持 502：401（admin token 错）是平台侧配置问题，透传成 401 会看起来像
// 调用方未授权；405/413/5xx 属实现或远端故障，调用方不应据远端细节行事。
// Remote 始终保留原始状态供诊断（Error() 文案含 "remote status N"）。
func remoteStatus(op string, status int) error {
	mapped := http.StatusBadGateway
	switch status {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict:
		// 409 也直通：组操作（#156）的"目标名已存在/整对值重复"要能传成冲突语义，
		// 塌缩成 502 会让调用方分不清"取值冲突"和"网关坏了"（#152 同类教训）。
		mapped = status
	}
	return &Error{Operation: op, Status: mapped, Remote: status, Err: fmt.Errorf("remote status %d", status)}
}
func badResponse(op string, err error) error {
	return &Error{Operation: op, Status: http.StatusBadGateway, Err: err}
}
