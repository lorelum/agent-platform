package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

const upstreamReadLimit int64 = 1 << 20

// anthropicVersion 是 Anthropic 目录请求固定携带的版本头（官方 List Models 示例值）。
const anthropicVersion = "2023-06-01"

// UpstreamsView：activeAlias 是某一协议槽与哪个预置组取值全等（ADR 0021 §1 按槽判定）。
// /admin/upstreams 只代表 responses 槽且结构不变（旧 CP 严格解码）；其余槽经
// /admin/protocols/{protocol}/upstreams 读取同一结构。
type UpstreamsView struct {
	Groups      []UpstreamGroupView `json:"groups"`
	ActiveAlias *string             `json:"activeAlias"`
}
type UpstreamModel struct {
	ID string `json:"id"`
}
type UpstreamModelList struct {
	Models []UpstreamModel `json:"models"`
}

// readFailure contains only a controlled classification. Never retain an upstream
// body, URL parsing error or Secret error (these may contain credentials).
type readFailure struct {
	status int
	code   string
}

func (e *readFailure) Error() string         { return e.code }
func readFail(status int, code string) error { return &readFailure{status, code} }
func writeReadFailure(w http.ResponseWriter, err error) {
	var failure *readFailure
	if !errors.As(err, &failure) {
		failure = &readFailure{503, "upstream_config_unavailable"}
	}
	writeError(w, failure.status, failure.code, "upstream read failed: "+failure.code)
}
func timedOut(ctx context.Context, err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout()
}
func (s *Store) readUpstreamFields(ctx context.Context) (map[string][]byte, error) {
	// Exactly one read; unlike writes, there is no optimistic retry or post-check.
	if err := ctx.Err(); err != nil {
		return nil, readFail(504, "upstream_config_timeout")
	}
	data, _, err := s.secret.Get(ctx)
	if err != nil {
		switch {
		case timedOut(ctx, err), errors.Is(err, context.Canceled):
			return nil, readFail(504, "upstream_config_timeout")
		case errors.Is(err, ErrSecretNotFound):
			return nil, readFail(503, "upstream_not_configured")
		default:
			return nil, readFail(503, "upstream_config_unavailable")
		}
	}
	return data.Fields, nil
}

// readGroup normalizes at the owner of the credential layout. Strings are copied
// out of the Secret response so later group writes cannot affect this request.
func (s *Store) readGroup(fields map[string][]byte, alias string) (string, string, error) {
	base := strings.TrimSpace(string(fields[PresetBaseURLKey(alias)]))
	key := strings.TrimSpace(string(fields[PresetAPIKeyKey(alias)]))
	if base == "" || key == "" {
		return "", "", readFail(404, "upstream_alias_not_found")
	}
	origin, err := validateUpstreamOrigin(base, s.opts.Matrix)
	if err != nil || ValidateUpstreamAPIKey(key) != nil {
		return "", "", readFail(502, "upstream_config_invalid")
	}
	return origin.String(), key, nil
}
func (a *AdminPlane) handleGetUpstreams(w http.ResponseWriter, r *http.Request, p Protocol) {
	snap := a.store.Load() // one actual snapshot captured at ingress
	ctx, cancel := context.WithTimeout(r.Context(), a.opts.ReadTimeout)
	defer cancel()
	fields, err := a.store.readUpstreamFields(ctx)
	if err != nil {
		writeReadFailure(w, err)
		return
	}
	view := UpstreamsView{Groups: make([]UpstreamGroupView, 0)}
	var slot UpstreamSlot
	configured := false
	if snap != nil {
		slot, configured = snap.slot(p)
	}
	for k := range fields {
		alias := aliasFromPresetBaseURLKey(k)
		if alias == "" {
			continue
		}
		base, key, err := a.store.readGroup(fields, alias)
		if err != nil {
			continue
		} // malformed/incomplete groups are never echoed
		view.Groups = append(view.Groups, UpstreamGroupView{Alias: alias, BaseURL: base, KeyFingerprint: KeyFingerprint(key)})
		if configured && base == slot.Origin.String() && key == slot.APIKey && (view.ActiveAlias == nil || alias < *view.ActiveAlias) {
			match := alias
			view.ActiveAlias = &match
		}
	}
	sort.Slice(view.Groups, func(i, j int) bool { return view.Groups[i].Alias < view.Groups[j].Alias })
	a.writeReadJSON(w, view, "upstream_config_unavailable")
}

// catalogProtocol 解析模型目录的 protocol 参数：缺省 responses；显式给出时必须恰好一个且为三协议之一（空、未知、重复均拒绝）。
func catalogProtocol(q url.Values) (Protocol, bool) {
	vals, given := q["protocol"]
	if !given {
		return ProtocolResponses, true
	}
	if len(vals) != 1 {
		return "", false
	}
	return parseProtocol(vals[0])
}

func (a *AdminPlane) handleGetUpstreamModels(w http.ResponseWriter, r *http.Request) {
	snap := a.store.Load()
	ctx, cancel := context.WithTimeout(r.Context(), a.opts.ReadTimeout)
	defer cancel()
	q := r.URL.Query()
	p, ok := catalogProtocol(q)
	if !ok {
		writeReadFailure(w, readFail(400, "invalid_argument"))
		return
	}
	alias := q.Get("alias")
	if alias != "" && !ValidUpstreamAlias(alias) {
		writeReadFailure(w, readFail(400, "invalid_argument"))
		return
	}
	var base, key string
	if alias == "" {
		// 协议默认槽只看该协议自己的槽：与预置组激活状态无关，未配置不跨槽补位。
		var slot UpstreamSlot
		configured := false
		if snap != nil {
			slot, configured = snap.slot(p)
		}
		if !configured {
			writeReadFailure(w, readFail(503, "upstream_not_configured"))
			return
		}
		base, key = slot.Origin.String(), slot.APIKey
	} else {
		fields, err := a.store.readUpstreamFields(ctx)
		if err != nil {
			writeReadFailure(w, err)
			return
		}
		base, key, err = a.store.readGroup(fields, alias)
		if err != nil {
			writeReadFailure(w, err)
			return
		}
	}
	view, err := a.fetchUpstreamModels(ctx, p, base, key)
	if err != nil {
		writeReadFailure(w, err)
		return
	}
	a.writeReadJSON(w, view, "upstream_unreachable")
}
func (a *AdminPlane) writeReadJSON(w http.ResponseWriter, view any, code string) {
	raw, err := json.Marshal(view)
	if err != nil || int64(len(raw)) > upstreamReadLimit {
		status := 502
		if code == "upstream_config_unavailable" {
			status = 503
		}
		writeReadFailure(w, readFail(status, code))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// fetchUpstreamModels 收集单一来源的全部模型 id。responses/chat（OpenAI 目录）为单次 GET，忽略分页字段；
// messages（Anthropic 目录）按 has_more/last_id 翻页。总预算（ctx）与 1MiB 读取上限跨页共享，不随页重置；
// 任一页失败整体失败，不返回截断结果。
func (a *AdminPlane) fetchUpstreamModels(ctx context.Context, p Protocol, base, key string) (UpstreamModelList, error) {
	var models []UpstreamModel
	after := ""
	budget := upstreamReadLimit
	for {
		page, err := a.fetchModelsPage(ctx, p, base, key, after, budget)
		if err != nil {
			return UpstreamModelList{}, err
		}
		budget -= page.bytes
		models = append(models, page.models...)
		if !page.hasMore {
			break
		}
		// 游标缺失或未前进即是上游分页异常：fail-closed，不反复请求直到预算耗尽。
		if page.lastID == "" || page.lastID == after {
			return UpstreamModelList{}, readFail(502, "upstream_unreachable")
		}
		after = page.lastID
	}
	if len(models) == 0 {
		return UpstreamModelList{}, readFail(502, "upstream_unreachable")
	}
	return UpstreamModelList{Models: models}, nil
}

type modelsPage struct {
	models  []UpstreamModel
	hasMore bool
	lastID  string
	bytes   int64
}

// fetchModelsPage 发起一次目录 GET：单请求上限 ModelsTimeout，同时受总预算 ctx 约束。
func (a *AdminPlane) fetchModelsPage(ctx context.Context, p Protocol, base, key, after string, budget int64) (modelsPage, error) {
	ctx, cancel := context.WithTimeout(ctx, a.opts.ModelsTimeout)
	defer cancel()
	fail := func(err error) (modelsPage, error) {
		if timedOut(ctx, err) || errors.Is(err, context.Canceled) {
			return modelsPage{}, readFail(504, "upstream_timeout")
		}
		return modelsPage{}, readFail(502, "upstream_unreachable")
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	target := base + "/v1/models"
	if p == ProtocolMessages {
		q := url.Values{"limit": {"1000"}}
		if after != "" {
			q.Set("after_id", after)
		}
		target += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Accept", "application/json")
	if p == ProtocolMessages {
		req.Header.Set("x-api-key", key)
		req.Header.Set("anthropic-version", anthropicVersion)
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := a.modelsClient.Do(req)
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 200:
	case 401, 403:
		return modelsPage{}, readFail(502, "upstream_auth_failed")
	case 404, 405:
		return modelsPage{}, readFail(502, "upstream_endpoint_unsupported")
	default:
		return modelsPage{}, readFail(502, "upstream_unreachable")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, budget+1))
	if err != nil {
		return fail(err)
	}
	if int64(len(raw)) > budget {
		return fail(nil)
	}
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		HasMore json.RawMessage `json:"has_more"`
		LastID  json.RawMessage `json:"last_id"`
	}
	// Unmarshal consumes the whole response and rejects any second JSON or garbage.
	if json.Unmarshal(raw, &doc) != nil {
		return fail(nil)
	}
	page := modelsPage{bytes: int64(len(raw))}
	if p == ProtocolMessages {
		var hasMore *bool
		if json.Unmarshal(doc.HasMore, &hasMore) != nil || hasMore == nil {
			return fail(nil)
		}
		page.hasMore = *hasMore
		if page.hasMore && json.Unmarshal(doc.LastID, &page.lastID) != nil {
			return fail(nil)
		}
	}
	for _, m := range doc.Data {
		if id := strings.TrimSpace(m.ID); id != "" {
			page.models = append(page.models, UpstreamModel{ID: id})
		}
	}
	return page, nil
}
