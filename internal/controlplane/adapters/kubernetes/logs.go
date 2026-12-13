package k8s

import (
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
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	ErrNoDeployment         = errors.New("k8s: container has no deployment")
	ErrNoReadyPod           = errors.New("k8s: no ready pod")
	ErrUnsupportedFramework = errors.New("k8s: unsupported framework")
	ErrRequestTimeout       = errors.New("k8s: request timed out")
)

const DefaultRequestTimeout = 5 * time.Second

type LogOptions struct {
	TailLines int
	Follow    bool
}

// LogReader 读取某个 container 对应 worker Pod 的日志流。
// deployment/framework 由 HTTP 层从 storage 的 container 快照解析，避免 k8s 包反向依赖 storage。
type LogReader interface {
	ReadContainerLogs(ctx context.Context, deployment, framework string, opts LogOptions) (io.ReadCloser, error)
}

type RESTLogReader struct {
	baseURL   *url.URL
	auth      ClientAuth
	namespace string
	client    *http.Client
	timeout   time.Duration
}

// parseAPIURL 校验 Kubernetes API URL 形态（仅 scheme+host，无 path/query/
// fragment/user；http/https）。RESTLogReader 与 client-go Client 构造共享。
func parseAPIURL(apiURL string) (*url.URL, error) {
	u, err := url.Parse(apiURL)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("invalid Kubernetes API URL %q", apiURL)
	}
	return u, nil
}

// NewRESTLogReader 构造标准库 Kubernetes REST reader；caFile 为空时使用系统 CA。
// 凭据 = ClientAuth（与 NewClient 同一套语义——#132）：BearerToken 静态，或
// BearerTokenFile 每请求读取（in-cluster 投影 token ~1h 轮换，读侧自动跟随）。
func NewRESTLogReader(apiURL string, auth ClientAuth, caFile, namespace string, client *http.Client) (*RESTLogReader, error) {
	u, err := parseAPIURL(apiURL)
	if err != nil {
		return nil, err
	}
	if err := auth.validate(); err != nil {
		return nil, err
	}
	if namespace == "" {
		return nil, errors.New("Kubernetes namespace is required")
	}
	if client == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		} else {
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
		}
		if caFile != "" {
			pem, err := os.ReadFile(caFile)
			if err != nil {
				return nil, fmt.Errorf("read Kubernetes CA file: %w", err)
			}
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("Kubernetes CA file contains no certificates")
			}
			transport.TLSClientConfig.RootCAs = pool
		}
		client = &http.Client{Transport: transport}
	}
	return &RESTLogReader{baseURL: u, auth: auth, namespace: namespace, client: client, timeout: DefaultRequestTimeout}, nil
}

type podList struct {
	Items []pod `json:"items"`
}
type pod struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Status struct {
		Phase      string         `json:"phase"`
		Conditions []podCondition `json:"conditions"`
	} `json:"status"`
}
type podCondition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

func (r *RESTLogReader) ReadContainerLogs(ctx context.Context, deployment, framework string, opts LogOptions) (io.ReadCloser, error) {
	if deployment == "" {
		return nil, ErrNoDeployment
	}
	if opts.TailLines < 1 || opts.TailLines > 10000 {
		return nil, fmt.Errorf("invalid tail lines %d", opts.TailLines)
	}
	container, ok := workerContainerName(strings.ToLower(framework))
	if !ok {
		return nil, fmt.Errorf("framework %q: %w", framework, ErrUnsupportedFramework)
	}
	podName, err := r.findReadyPod(ctx, deployment)
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/log", url.PathEscape(r.namespace), url.PathEscape(podName))
	query := url.Values{}
	query.Set("tailLines", strconv.Itoa(opts.TailLines))
	query.Set("follow", strconv.FormatBool(opts.Follow))
	query.Set("container", container)
	resp, err := r.do(ctx, http.MethodGet, path, query)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, fmt.Errorf("Kubernetes pod log request returned %s", resp.Status)
	}
	return resp.Body, nil
}

func (r *RESTLogReader) findReadyPod(ctx context.Context, deployment string) (string, error) {
	query := url.Values{"labelSelector": []string{"worker=" + deployment}}
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods", url.PathEscape(r.namespace))
	resp, err := r.do(ctx, http.MethodGet, path, query)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return "", fmt.Errorf("Kubernetes pod list returned %s", resp.Status)
	}
	var list podList
	dec := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	if err := dec.Decode(&list); err != nil {
		return "", fmt.Errorf("decode Kubernetes pod list: %w", err)
	}
	ready := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		if item.Metadata.Name == "" || item.Status.Phase != "Running" || !podReady(item.Status.Conditions) {
			continue
		}
		ready = append(ready, item.Metadata.Name)
	}
	if len(ready) == 0 {
		return "", ErrNoReadyPod
	}
	sort.Strings(ready)
	return ready[0], nil
}

func podReady(conditions []podCondition) bool {
	for _, condition := range conditions {
		if condition.Type == "Ready" && condition.Status == "True" {
			return true
		}
	}
	return false
}

func (r *RESTLogReader) do(ctx context.Context, method, path string, query url.Values) (*http.Response, error) {
	u := *r.baseURL
	u.Path = strings.TrimRight(r.baseURL.Path, "/") + path
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build Kubernetes request: %w", err)
	}
	// token 文件每请求读取：投影 token 轮换后无感跟随（日志请求低频，读取代价可忽略）
	token := r.auth.BearerToken
	if r.auth.BearerTokenFile != "" {
		b, err := os.ReadFile(r.auth.BearerTokenFile)
		if err != nil {
			return nil, fmt.Errorf("read Kubernetes token file: %w", err)
		}
		token = strings.TrimSpace(string(b))
		if token == "" {
			// 空文件拒绝——不发送畸形的 "Authorization: Bearer"（先例：gateway k8srest 空 token 拒绝）
			return nil, errors.New("Kubernetes token 文件为空")
		}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	return doWithHeaderTimeout(r.client, req, r.timeout)
}

type cancelReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelReadCloser) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

// doWithHeaderTimeout bounds only the time until response headers arrive. Once headers
// are received, the response body is intentionally governed by the caller context so
// a follow log stream is not killed by a total request timeout.
func doWithHeaderTimeout(client *http.Client, req *http.Request, timeout time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	req = req.WithContext(ctx)
	type headerResult struct {
		resp *http.Response
		err  error
	}
	// Ownership transfers only when a receiver accepts the result.
	result := make(chan headerResult)
	go func() {
		resp, err := client.Do(req)
		select {
		case result <- headerResult{resp: resp, err: err}:
		case <-ctx.Done():
			if err == nil {
				_ = resp.Body.Close()
			}
		}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case out := <-result:
		if out.err != nil {
			cancel()
			return nil, out.err
		}
		out.resp.Body = &cancelReadCloser{ReadCloser: out.resp.Body, cancel: cancel}
		return out.resp, nil
	case <-timer.C:
		cancel()
		return nil, fmt.Errorf("%w: %s", ErrRequestTimeout, req.URL.Path)
	case <-ctx.Done():
		cancel()
		return nil, ctx.Err()
	}
}
