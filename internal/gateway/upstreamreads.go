package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
)

const upstreamReadLimit int64 = 1 << 20

// UpstreamsView：activeAlias 保持为 responses 槽（旧读者兼容）；activeAliases 按协议槽
// 分别判定（ADR 0021 §1），三个键恒在，无匹配组为 null。
type UpstreamsView struct {
	Groups        []UpstreamGroupView  `json:"groups"`
	ActiveAlias   *string              `json:"activeAlias"`
	ActiveAliases map[Protocol]*string `json:"activeAliases"`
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
func (a *AdminPlane) handleGetUpstreams(w http.ResponseWriter, r *http.Request) {
	snap := a.store.Load() // one actual snapshot captured at ingress
	ctx, cancel := context.WithTimeout(r.Context(), a.opts.ReadTimeout)
	defer cancel()
	fields, err := a.store.readUpstreamFields(ctx)
	if err != nil {
		writeReadFailure(w, err)
		return
	}
	view := UpstreamsView{Groups: make([]UpstreamGroupView, 0), ActiveAliases: make(map[Protocol]*string, len(protocols))}
	for _, p := range protocols {
		view.ActiveAliases[p] = nil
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
		if snap == nil {
			continue
		}
		for _, p := range protocols {
			slot, ok := snap.slot(p)
			if cur := view.ActiveAliases[p]; ok && base == slot.Origin.String() && key == slot.APIKey && (cur == nil || alias < *cur) {
				match := alias
				view.ActiveAliases[p] = &match
			}
		}
	}
	view.ActiveAlias = view.ActiveAliases[ProtocolResponses]
	sort.Slice(view.Groups, func(i, j int) bool { return view.Groups[i].Alias < view.Groups[j].Alias })
	a.writeReadJSON(w, view, "upstream_config_unavailable")
}
func (a *AdminPlane) handleGetUpstreamModels(w http.ResponseWriter, r *http.Request) {
	snap := a.store.Load()
	ctx, cancel := context.WithTimeout(r.Context(), a.opts.ReadTimeout)
	defer cancel()
	alias := r.URL.Query().Get("alias")
	if alias != "" && !ValidUpstreamAlias(alias) {
		writeReadFailure(w, readFail(400, "invalid_argument"))
		return
	}
	var base, key string
	if alias == "" {
		if snap == nil {
			writeReadFailure(w, readFail(503, "upstream_not_configured"))
			return
		}
		base, key = snap.UpstreamOrigin.String(), snap.UpstreamAPIKey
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
	view, err := a.fetchUpstreamModels(ctx, base, key)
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
func (a *AdminPlane) fetchUpstreamModels(ctx context.Context, base, key string) (UpstreamModelList, error) {
	ctx, cancel := context.WithTimeout(ctx, a.opts.ModelsTimeout)
	defer cancel()
	fail := func(err error) (UpstreamModelList, error) {
		if timedOut(ctx, err) || errors.Is(err, context.Canceled) {
			return UpstreamModelList{}, readFail(504, "upstream_timeout")
		}
		return UpstreamModelList{}, readFail(502, "upstream_unreachable")
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/models", nil)
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := a.modelsClient.Do(req)
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 200:
	case 401, 403:
		return UpstreamModelList{}, readFail(502, "upstream_auth_failed")
	case 404, 405:
		return UpstreamModelList{}, readFail(502, "upstream_endpoint_unsupported")
	default:
		return UpstreamModelList{}, readFail(502, "upstream_unreachable")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, upstreamReadLimit+1))
	if err != nil {
		return fail(err)
	}
	if int64(len(raw)) > upstreamReadLimit {
		return fail(nil)
	}
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	// Unmarshal consumes the whole response and rejects any second JSON or garbage.
	if json.Unmarshal(raw, &doc) != nil {
		return fail(nil)
	}
	view := UpstreamModelList{Models: make([]UpstreamModel, 0, len(doc.Data))}
	for _, m := range doc.Data {
		if id := strings.TrimSpace(m.ID); id != "" {
			view.Models = append(view.Models, UpstreamModel{ID: id})
		}
	}
	if len(view.Models) == 0 {
		return fail(nil)
	}
	return view, nil
}
