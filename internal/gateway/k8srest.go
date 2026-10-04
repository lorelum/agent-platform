package gateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// K8sRESTStore —— 标准库实现的 SecretStore（ADR 0003：gateway 二进制
// stdlib-only，不引入 client-go）。直连 Kubernetes API：
//
//	GET   /api/v1/namespaces/{ns}/secrets/{name}                                      初始加载与 relist（单对象）
//	GET   /api/v1/namespaces/{ns}/secrets?watch=true&fieldSelector=metadata.name=…    增量 watch（集合路径）
//	PATCH ...（application/merge-patch+json，只写自有字段）
//
// 认证：projected ServiceAccount token——每次请求/连接前重读 token 文件
// （kubelet 会轮换；缓存旧 token 重连会 401）。CA 一次加载（集群 CA 不会轮换）。
// 所有请求的超时由调用方经 ctx 传入（Store 侧统一控制）。
type K8sRESTStore struct {
	apiBase    *url.URL
	namespace  string
	secretName string
	tokenFile  string
	client     *http.Client
}

// secretObject 是 v1.Secret 的最小解析面（stdlib-only：不引入 k8s apimachinery）。
type secretObject struct {
	Metadata struct {
		ResourceVersion string `json:"resourceVersion"`
	} `json:"metadata"`
	Data map[string][]byte `json:"data"`
}

// statusObject 是 watch ERROR 帧携带的 v1.Status 最小解析面（code 用于区分 410）。
type statusObject struct {
	Code   int    `json:"code"`
	Reason string `json:"reason"`
}

// NewK8sRESTStore 构造 REST 客户端。https 时必须提供可读且有效的 CA 文件
// （fail-closed，不做降级跳过校验）。
func NewK8sRESTStore(apiBase, namespace, secretName, tokenFile, caFile string) (*K8sRESTStore, error) {
	base, err := url.Parse(strings.TrimSuffix(apiBase, "/"))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("K8S API 地址非法: %q (err=%v)", apiBase, err)
	}
	transport := &http.Transport{Proxy: nil}
	if base.Scheme == "https" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("读取集群 CA 失败（fail-closed）: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("CA 文件无有效证书: %s", caFile)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &K8sRESTStore{
		apiBase:    base,
		namespace:  namespace,
		secretName: secretName,
		tokenFile:  tokenFile,
		client:     &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

// token 每次重读：kubelet 投影 token 会轮换，绝不缓存（ADR 0003）。
func (s *K8sRESTStore) token() (string, error) {
	b, err := os.ReadFile(s.tokenFile)
	if err != nil {
		return "", fmt.Errorf("读取 ServiceAccount token 失败: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("ServiceAccount token 文件为空: %s", s.tokenFile)
	}
	return tok, nil
}

func (s *K8sRESTStore) secretPath() string {
	return fmt.Sprintf("/api/v1/namespaces/%s/secrets/%s", s.namespace, s.secretName)
}

// secretsCollectionPath 是 watch 的落点：集合路径 + fieldSelector 圈定单对象。
// k8s 1.36 实测（2026-09-09 live）：单对象路径带 ?watch=true 被归类为 get 动词，
// 服务端直接返回明文 Secret 对象而非 watch 流——不能作为 watch 端点。
func (s *K8sRESTStore) secretsCollectionPath() string {
	return fmt.Sprintf("/api/v1/namespaces/%s/secrets", s.namespace)
}

// Get implements SecretStore（单对象 GET；relist 也走这里，不使用 collection list，
// 因此 RBAC 只需 get/watch/patch——ADR 0003）。
func (s *K8sRESTStore) Get(ctx context.Context) (SecretData, string, error) {
	tok, err := s.token()
	if err != nil {
		return SecretData{}, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.apiBase.String()+s.secretPath(), nil)
	if err != nil {
		return SecretData{}, "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return SecretData{}, "", fmt.Errorf("GET secret: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound:
		return SecretData{}, "", fmt.Errorf("%w: %s/%s", ErrSecretNotFound, s.namespace, s.secretName)
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		// 不回显 body（可能含路径/权限细节），状态码足够定位
		return SecretData{}, "", fmt.Errorf("GET secret: HTTP %d（token 或 RBAC 问题）", resp.StatusCode)
	default:
		return SecretData{}, "", fmt.Errorf("GET secret: HTTP %d", resp.StatusCode)
	}
	var obj secretObject
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&obj); err != nil {
		return SecretData{}, "", fmt.Errorf("解析 secret: %w", err)
	}
	return SecretData{Fields: obj.Data}, obj.Metadata.ResourceVersion, nil
}

// Watch implements SecretStore：阻塞推送事件直到 ctx 取消或流异常。
// 走集合路径 + fieldSelector（RBAC 的 watch 动词对 fieldSelector 匹配
// resourceNames 的集合 watch 生效，无需 list 权限——ADR 0003 最小权限不变）。
// 410（resourceVersion 过期）返回 ErrWatchGone 供上层立即 relist；
// 未知事件类型不静默吞——作为错误返回触发 relist（ADR 0003）。
func (s *K8sRESTStore) Watch(ctx context.Context, sinceRV string, events chan<- Event) error {
	tok, err := s.token()
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("watch", "true")
	if sinceRV != "" {
		q.Set("resourceVersion", sinceRV)
	}
	q.Set("allowWatchBookmarks", "true")
	q.Set("fieldSelector", "metadata.name="+s.secretName)
	target := s.apiBase.String() + s.secretsCollectionPath() + "?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("watch 连接失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		return ErrWatchGone
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("watch: HTTP %d", resp.StatusCode)
	}

	dec := json.NewDecoder(resp.Body)
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("watch 流中断: %w", err)
		}
		var frame struct {
			Type   string          `json:"type"`
			Object json.RawMessage `json:"object"`
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			return fmt.Errorf("解析 watch 帧: %w", err)
		}
		// 200 但帧里没有 object 字段 = 对端没按 watch 流处理（2026-09-09 live：
		// 单对象路径 watch 被 1.36 当作 get，返回明文 Secret 对象）。
		// 带上下文报错，避免退化成无信息的 "unexpected end of JSON input"。
		// 内容零回显（#183 P0）：该异常响应可能是明文 Secret JSON，base64
		// 不是脱敏——只报帧类型与长度，绝不把原始字节拼进错误串。
		if len(frame.Object) == 0 {
			return fmt.Errorf("watch 帧缺 object 字段（type=%q，帧长 %d 字节，响应疑似非 watch 流，内容已省略）", frame.Type, len(raw))
		}
		// ERROR 帧是本流的终止信号：立即结束 watch 交由上层 relist——
		// 不继续读同一流（PR #67 review S2；410 类返回 ErrWatchGone 走立即 relist）
		if frame.Type == "ERROR" {
			var st statusObject
			_ = json.Unmarshal(frame.Object, &st)
			if st.Code == http.StatusGone {
				return ErrWatchGone
			}
			return fmt.Errorf("watch ERROR 帧（code=%d reason=%q）", st.Code, st.Reason)
		}
		var obj secretObject
		if err := json.Unmarshal(frame.Object, &obj); err != nil {
			return fmt.Errorf("解析 watch 帧: %w", err)
		}
		ev, err := watchEvent(frame.Type, obj)
		if err != nil {
			return err
		}
		select {
		case events <- ev:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func watchEvent(typ string, obj secretObject) (Event, error) {
	switch typ {
	case "ADDED":
		return Event{Type: EventAdded, RV: obj.Metadata.ResourceVersion, Data: SecretData{Fields: obj.Data}}, nil
	case "MODIFIED":
		return Event{Type: EventModified, RV: obj.Metadata.ResourceVersion, Data: SecretData{Fields: obj.Data}}, nil
	case "DELETED":
		return Event{Type: EventDeleted, RV: obj.Metadata.ResourceVersion}, nil
	case "BOOKMARK":
		return Event{Type: EventBookmark, RV: obj.Metadata.ResourceVersion}, nil
	default:
		return Event{}, fmt.Errorf("watch 未知事件类型 %q（不静默吞，触发 relist）", typ)
	}
}

// Patch implements SecretStore：JSON Merge Patch 只写自有字段，不覆盖 Secret 的
// 其他键或元数据（map[string][]byte 的 JSON 编码即 base64 data 形态）。remove 中的
// 键以 null 置删——改名靠"同一次请求内增新键 + 删旧键"拿原子性（一次 PATCH = 一次
// 写入事务；RBAC 只有单对象 get/watch/patch，用不了 update）。
// preconditionRV 非空时携带 metadata.resourceVersion 作为乐观并发前置条件：
// 与 apiserver 当前值不一致 → 409 → ErrSecretConflict（写入不落盘）。这是
// k8s API 的标准 PATCH 语义（patch 中包含 resourceVersion 即视为前置条件）；
// #186 起预置组写路径使用，live 行为验证项见该 issue。
func (s *K8sRESTStore) Patch(ctx context.Context, set map[string][]byte, remove []string, preconditionRV string) (SecretData, string, error) {
	tok, err := s.token()
	if err != nil {
		return SecretData{}, "", fmt.Errorf("%w: request could not be prepared", ErrSecretWriteRejected)
	}
	fields := make(map[string]any, len(set)+len(remove))
	for k, v := range set {
		fields[k] = v
	}
	for _, k := range remove {
		fields[k] = nil
	}
	body := map[string]any{"data": fields}
	if preconditionRV != "" {
		body["metadata"] = map[string]any{"resourceVersion": preconditionRV}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return SecretData{}, "", fmt.Errorf("%w: patch encoding", ErrSecretWriteRejected)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, s.apiBase.String()+s.secretPath(), bytes.NewReader(raw))
	if err != nil {
		return SecretData{}, "", fmt.Errorf("%w: request could not be prepared", ErrSecretWriteRejected)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/merge-patch+json")
	req.Header.Set("Accept", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return SecretData{}, "", fmt.Errorf("patch secret: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout:
		if resp.StatusCode != http.StatusConflict {
			return SecretData{}, "", fmt.Errorf("%w: HTTP %d", ErrSecretWriteRejected, resp.StatusCode)
		}
		return SecretData{}, "", fmt.Errorf("%w: %s/%s（读-判-写窗口内有并发写）", ErrSecretConflict, s.namespace, s.secretName)
	default:
		return SecretData{}, "", fmt.Errorf("patch secret: HTTP %d", resp.StatusCode)
	}
	var obj secretObject
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&obj); err != nil {
		return SecretData{}, "", fmt.Errorf("解析 patch 响应: %w", err)
	}
	if strings.TrimSpace(obj.Metadata.ResourceVersion) == "" {
		return SecretData{}, "", errors.New("patch response missing resourceVersion")
	}
	return SecretData{Fields: obj.Data}, obj.Metadata.ResourceVersion, nil
}
