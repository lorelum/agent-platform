package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// APIError represents a structured Control Plane error response.
type APIError struct {
	Status     int
	Code       string
	Message    string
	TraceID    string
	RetryAfter string
	RawBody    string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		if e.TraceID != "" {
			return fmt.Sprintf("http %d %s (traceId=%s)", e.Status, e.Code, e.TraceID)
		}
		return fmt.Sprintf("http %d %s", e.Status, e.Code)
	}
	return fmt.Sprintf("http %d (unstructured remote error)", e.Status)
}

type errorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Status  int    `json:"status"`
		TraceID string `json:"traceId"`
	} `json:"error"`
}

// OpenAPI DTOs matching contracts/http/control-plane.yaml.

type SandboxRangeLimit struct {
	Default int `json:"default"`
	Min     int `json:"min"`
	Max     int `json:"max"`
}

type SandboxResourceProfile struct {
	Name                string `json:"name"`
	CPUMillis           int64  `json:"cpuMillis"`
	MemoryMiB           int64  `json:"memoryMiB"`
	EphemeralStorageMiB int64  `json:"ephemeralStorageMiB"`
	WorkVolumeMiB       int64  `json:"workVolumeMiB"`
	DaemonStateMiB      int64  `json:"daemonStateMiB"`
}

type SandboxQuotas struct {
	CallerMaxActive int `json:"callerMaxActive"`
	CallerMaxQueued int `json:"callerMaxQueued"`
	GlobalMaxActive int `json:"globalMaxActive"`
	GlobalMaxQueued int `json:"globalMaxQueued"`
}

type SandboxLimits struct {
	QueueTimeoutSeconds         SandboxRangeLimit `json:"queueTimeoutSeconds"`
	ProvisioningTimeoutSeconds  SandboxRangeLimit `json:"provisioningTimeoutSeconds"`
	IdleTimeoutSeconds          SandboxRangeLimit `json:"idleTimeoutSeconds"`
	TTLSeconds                  SandboxRangeLimit `json:"ttlSeconds"`
	RetentionHours              int               `json:"retentionHours"`
	UploadDirCompressedMaxBytes int64             `json:"uploadDirCompressedMaxBytes"`
	UploadDirUncompressedMax    int64             `json:"uploadDirUncompressedMaxBytes"`
	UploadFileMaxBytes          int64             `json:"uploadFileMaxBytes"`
	ExportUncompressedMaxBytes  int64             `json:"exportUncompressedMaxBytes"`
	ExecStdinMaxBytes           int64             `json:"execStdinMaxBytes"`
	ExecWaitMaxMs               int               `json:"execWaitMaxMs"`
	LogTotalRetainedMaxBytes    int64             `json:"logTotalRetainedMaxBytes"`
	LogStreamRetainedMaxBytes   int64             `json:"logStreamRetainedMaxBytes"`
	LogSliceMaxBytes            int64             `json:"logSliceMaxBytes"`
}

type SandboxCapabilities struct {
	ContractVersion        string                   `json:"contractVersion"`
	CallerID               string                   `json:"callerId"`
	ModelCapabilityEnabled bool                     `json:"modelCapabilityEnabled"`
	AllowedNetworks        []string                 `json:"allowedNetworks"`
	ResourceProfiles       []SandboxResourceProfile `json:"resourceProfiles"`
	Quotas                 SandboxQuotas            `json:"quotas"`
	Limits                 SandboxLimits            `json:"limits"`
}

type SandboxTemplate struct {
	Name              string            `json:"name"`
	Platform          string            `json:"platform"`
	ImageDigest       string            `json:"imageDigest"`
	DaemonImageDigest string            `json:"daemonImageDigest"`
	UID               int64             `json:"uid"`
	GID               int64             `json:"gid"`
	DefaultWorkdir    string            `json:"defaultWorkdir"`
	DefaultNetwork    string            `json:"defaultNetwork"`
	ResourceProfile   string            `json:"resourceProfile"`
	DefaultEnv        map[string]string `json:"defaultEnv"`
}

type SandboxTemplateList struct {
	Items []SandboxTemplate `json:"items"`
}

type SandboxTemplateSnapshot struct {
	Name                string `json:"name"`
	Platform            string `json:"platform"`
	ImageDigest         string `json:"imageDigest"`
	DaemonImageDigest   string `json:"daemonImageDigest"`
	UID                 int64  `json:"uid"`
	GID                 int64  `json:"gid"`
	DefaultWorkdir      string `json:"defaultWorkdir"`
	CPUMillis           int64  `json:"cpuMillis"`
	MemoryMiB           int64  `json:"memoryMiB"`
	EphemeralStorageMiB int64  `json:"ephemeralStorageMiB"`
	WorkVolumeMiB       int64  `json:"workVolumeMiB"`
}

type SandboxCreateRequest struct {
	Template                   string            `json:"template"`
	ResourceProfile            string            `json:"resourceProfile,omitempty"`
	Network                    string            `json:"network,omitempty"`
	QueueTimeoutSeconds        int               `json:"queueTimeoutSeconds,omitempty"`
	ProvisioningTimeoutSeconds int               `json:"provisioningTimeoutSeconds,omitempty"`
	IdleTimeoutSeconds         int               `json:"idleTimeoutSeconds,omitempty"`
	TTLSeconds                 int               `json:"ttlSeconds,omitempty"`
	Labels                     map[string]string `json:"labels,omitempty"`
}

type SandboxView struct {
	ID                 string                  `json:"id"`
	CreateKey          string                  `json:"createKey"`
	State              string                  `json:"state"`
	TerminationReason  *string                 `json:"terminationReason"`
	WriteFenced        bool                    `json:"writeFenced"`
	Network            string                  `json:"network"`
	ResourceProfile    string                  `json:"resourceProfile"`
	TemplateSnapshot   SandboxTemplateSnapshot `json:"templateSnapshot"`
	Labels             map[string]string       `json:"labels"`
	PodUID             *string                 `json:"podUid"`
	CreatedAt          string                  `json:"createdAt"`
	QueueDeadlineAt    string                  `json:"queueDeadlineAt"`
	DequeuedAt         *string                 `json:"dequeuedAt"`
	ReadyAt            *string                 `json:"readyAt"`
	DeadlineAt         *string                 `json:"deadlineAt"`
	IdleTimeoutSeconds int                     `json:"idleTimeoutSeconds"`
	CancelRequestedAt  *string                 `json:"cancelRequestedAt"`
	TerminatedAt       *string                 `json:"terminatedAt"`
	RetentionExpiresAt *string                 `json:"retentionExpiresAt"`
	ContentAvailable   bool                    `json:"contentAvailable"`
}

type SandboxCreateKeyLookup struct {
	CreateKey          string      `json:"createKey"`
	RequestFingerprint string      `json:"requestFingerprint"`
	Sandbox            SandboxView `json:"sandbox"`
}

type SandboxList struct {
	Items      []SandboxView `json:"items"`
	NextCursor *string       `json:"nextCursor"`
}

type SandboxUploadReceipt struct {
	SandboxID          string  `json:"sandboxId"`
	UploadKey          string  `json:"uploadKey"`
	RequestFingerprint string  `json:"requestFingerprint"`
	Mode               string  `json:"mode"`
	Target             string  `json:"target"`
	ContentSHA256      string  `json:"contentSha256"`
	Status             string  `json:"status"`
	Source             *string `json:"source"`
	CompressedBytes    int64   `json:"compressedBytes"`
	UncompressedBytes  int64   `json:"uncompressedBytes"`
	EntryCount         int     `json:"entryCount"`
	CommittedAt        *string `json:"committedAt"`
	ErrorCode          *string `json:"errorCode"`
	ContentAvailable   bool    `json:"contentAvailable"`
}

type SandboxExportRequest struct {
	Paths   []string `json:"paths"`
	Exclude []string `json:"exclude,omitempty"`
	Format  string   `json:"format,omitempty"`
}

type SandboxExportManifestEntry struct {
	Path       string `json:"path"`
	Kind       string `json:"kind"`
	Size       int64  `json:"size"`
	Mode       string `json:"mode"`
	SHA256     string `json:"sha256,omitempty"`
	LinkTarget string `json:"linkTarget,omitempty"`
}

type SandboxExportManifest struct {
	ManifestVersion   string                       `json:"manifestVersion"`
	Complete          bool                         `json:"complete"`
	Source            string                       `json:"source"`
	SandboxID         string                       `json:"sandboxId"`
	PodUID            string                       `json:"podUid"`
	ExportedAt        string                       `json:"exportedAt"`
	ArchiveSHA256     string                       `json:"archiveSha256"`
	ArchiveBytes      int64                        `json:"archiveBytes"`
	UncompressedBytes int64                        `json:"uncompressedBytes"`
	EntryCount        int                          `json:"entryCount"`
	Entries           []SandboxExportManifestEntry `json:"entries"`
}

type SandboxExecRequest struct {
	Argv           []string          `json:"argv"`
	Cwd            string            `json:"cwd,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	StdinBase64    string            `json:"stdinBase64,omitempty"`
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty"`
	InjectGateway  bool              `json:"injectGateway,omitempty"`
}

type SandboxExecKillRequest struct {
	GracePeriodSeconds int `json:"gracePeriodSeconds,omitempty"`
}

type SandboxExecView struct {
	ExecID              string  `json:"execId"`
	SandboxID           string  `json:"sandboxId"`
	OpKey               string  `json:"opKey"`
	RequestFingerprint  string  `json:"requestFingerprint"`
	Cwd                 string  `json:"cwd"`
	TimeoutSeconds      int     `json:"timeoutSeconds"`
	InjectGateway       bool    `json:"injectGateway"`
	Status              string  `json:"status"`
	Source              string  `json:"source"`
	ExitCode            *int    `json:"exitCode"`
	Signal              *int    `json:"signal"`
	TimedOut            bool    `json:"timedOut"`
	TerminatedBy        *string `json:"terminatedBy"`
	StdoutBytes         int64   `json:"stdoutBytes"`
	StdoutRetainedBytes int64   `json:"stdoutRetainedBytes"`
	StdoutTruncated     bool    `json:"stdoutTruncated"`
	StderrBytes         int64   `json:"stderrBytes"`
	StderrRetainedBytes int64   `json:"stderrRetainedBytes"`
	StderrTruncated     bool    `json:"stderrTruncated"`
	ReapClean           *bool   `json:"reapClean"`
	CreatedAt           string  `json:"createdAt"`
	StartedAt           *string `json:"startedAt"`
	FinishedAt          *string `json:"finishedAt"`
	ErrorCode           *string `json:"errorCode"`
	ContentAvailable    bool    `json:"contentAvailable"`
	WaitTimedOut        bool    `json:"waitTimedOut"`
}

type LogSlice struct {
	Stream       string
	Offset       int64
	NextOffset   int64
	TotalBytes   int64
	EmittedBytes int64
	Truncated    bool
	EOF          bool
	SliceSHA256  string
	Source       string
	Data         []byte
}

type LogDownloadResult struct {
	Stream       string
	Data         []byte
	TotalBytes   int64
	EmittedBytes int64
	Truncated    bool
	Slices       int
}

type ExportDownloadResult struct {
	ArchivePath    string
	ArchiveBytes   int64
	ArchiveSHA256  string
	ManifestRaw    []byte
	Manifest       SandboxExportManifest
	TTFB           time.Duration
	TotalDuration  time.Duration
}

// Client talks exclusively to the public Control Plane HTTP API.
type Client struct {
	baseURL       string
	token         string
	httpClient    *http.Client
	streamClient  *http.Client
	httpTimeout   time.Duration
	streamTimeout time.Duration
}

func NewClient(baseURL, token, caFile string, httpTimeout, streamTimeout time.Duration) (*Client, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid base URL %q", baseURL)
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("sandbox bearer token is required")
	}
	if httpTimeout <= 0 {
		httpTimeout = 45 * time.Second
	}
	if streamTimeout <= 0 {
		streamTimeout = 330 * time.Second
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("CA file %q contained no valid PEM certificates", caFile)
		}
		transport.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    pool,
		}
	}
	noRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{
		baseURL:       baseURL,
		token:         token,
		httpClient:    &http.Client{Transport: transport, Timeout: httpTimeout, CheckRedirect: noRedirect},
		streamClient:  &http.Client{Transport: transport, Timeout: streamTimeout, CheckRedirect: noRedirect},
		httpTimeout:   httpTimeout,
		streamTimeout: streamTimeout,
	}, nil
}

func (c *Client) WithHTTPClient(hc *http.Client) {
	c.httpClient = hc
	c.streamClient = hc
}

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	// Wrap non-nil POST/DELETE bodies in io.NopCloser so Go's http.NewRequest
	// does NOT auto-populate req.GetBody and silently replay keyed writes on a
	// broken keep-alive connection.
	if body != nil && method != http.MethodGet && method != http.MethodHead {
		body = io.NopCloser(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	return req, nil
}

func decodeAPIError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	apiErr := &APIError{
		Status:     resp.StatusCode,
		RetryAfter: resp.Header.Get("Retry-After"),
	}
	var env errorEnvelope
	if json.Unmarshal(raw, &env) == nil && isSafeErrorCode(env.Error.Code) {
		apiErr.Code = env.Error.Code
		if isSafeTraceID(env.Error.TraceID) {
			apiErr.TraceID = env.Error.TraceID
		}
	}
	return apiErr
}

func isSafeErrorCode(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func isSafeTraceID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (c *Client) doJSON(ctx context.Context, method, path string, headers map[string]string, reqBody any, out any, allowedStatuses ...int) (int, http.Header, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		data, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}
	req, err := c.newRequest(ctx, method, path, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	ok := false
	for _, s := range allowedStatuses {
		if resp.StatusCode == s {
			ok = true
			break
		}
	}
	if !ok {
		return resp.StatusCode, resp.Header, decodeAPIError(resp)
	}
	if out != nil {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		if err != nil {
			return resp.StatusCode, resp.Header, fmt.Errorf("read json response: %w", err)
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, resp.Header, fmt.Errorf("decode json response: %w", err)
		}
	}
	return resp.StatusCode, resp.Header, nil
}

func (c *Client) GetCapabilities(ctx context.Context) (SandboxCapabilities, error) {
	var out SandboxCapabilities
	_, _, err := c.doJSON(ctx, http.MethodGet, "/v1/sandbox/capabilities", nil, nil, &out, http.StatusOK)
	return out, err
}

func (c *Client) ListTemplates(ctx context.Context) (SandboxTemplateList, error) {
	var out SandboxTemplateList
	_, _, err := c.doJSON(ctx, http.MethodGet, "/v1/sandbox/templates", nil, nil, &out, http.StatusOK)
	return out, err
}

func (c *Client) GetTemplate(ctx context.Context, name string) (SandboxTemplate, error) {
	var out SandboxTemplate
	_, _, err := c.doJSON(ctx, http.MethodGet, "/v1/sandbox/templates/"+url.PathEscape(name), nil, nil, &out, http.StatusOK)
	return out, err
}

func (c *Client) CreateSandbox(ctx context.Context, createKey string, req SandboxCreateRequest) (SandboxView, int, string, error) {
	var out SandboxView
	status, hdr, err := c.doJSON(ctx, http.MethodPost, "/v1/sandboxes", map[string]string{
		"Idempotency-Key": createKey,
	}, req, &out, http.StatusAccepted, http.StatusOK)
	loc := ""
	if hdr != nil {
		loc = hdr.Get("Location")
	}
	return out, status, loc, err
}

func (c *Client) GetSandbox(ctx context.Context, sandboxID string) (SandboxView, error) {
	var out SandboxView
	_, _, err := c.doJSON(ctx, http.MethodGet, "/v1/sandboxes/"+url.PathEscape(sandboxID), nil, nil, &out, http.StatusOK)
	return out, err
}

func (c *Client) ListSandboxes(ctx context.Context, state string, limit int) (SandboxList, error) {
	q := url.Values{}
	if state != "" {
		q.Set("state", state)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	p := "/v1/sandboxes"
	if encoded := q.Encode(); encoded != "" {
		p += "?" + encoded
	}
	var out SandboxList
	_, _, err := c.doJSON(ctx, http.MethodGet, p, nil, nil, &out, http.StatusOK)
	return out, err
}

func (c *Client) GetSandboxByCreateKey(ctx context.Context, createKey string) (SandboxCreateKeyLookup, error) {
	var out SandboxCreateKeyLookup
	_, _, err := c.doJSON(ctx, http.MethodGet, "/v1/sandbox/create-keys/"+url.PathEscape(createKey), nil, nil, &out, http.StatusOK)
	return out, err
}

func (c *Client) DeleteSandbox(ctx context.Context, sandboxID string) (SandboxView, int, error) {
	var out SandboxView
	status, _, err := c.doJSON(ctx, http.MethodDelete, "/v1/sandboxes/"+url.PathEscape(sandboxID), nil, nil, &out, http.StatusAccepted, http.StatusOK)
	return out, status, err
}

func (c *Client) Upload(ctx context.Context, sandboxID, uploadKey, mode, target, contentType, contentSHA256 string, body io.Reader, contentLength int64) (SandboxUploadReceipt, int, error) {
	var out SandboxUploadReceipt
	req, err := c.newRequest(ctx, http.MethodPost, "/v1/sandboxes/"+url.PathEscape(sandboxID)+"/uploads", body)
	if err != nil {
		return out, 0, err
	}
	req.Header.Set("Idempotency-Key", uploadKey)
	req.Header.Set("X-AP-Upload-Mode", mode)
	req.Header.Set("X-AP-Upload-Target", target)
	req.Header.Set("X-AP-Content-SHA256", contentSHA256)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	resp, err := c.streamClient.Do(req)
	if err != nil {
		return out, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return out, resp.StatusCode, decodeAPIError(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return out, resp.StatusCode, fmt.Errorf("read upload receipt: %w", err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, resp.StatusCode, fmt.Errorf("decode upload receipt: %w", err)
	}
	return out, resp.StatusCode, nil
}

func (c *Client) GetUploadByKey(ctx context.Context, sandboxID, uploadKey string) (SandboxUploadReceipt, error) {
	var out SandboxUploadReceipt
	_, _, err := c.doJSON(ctx, http.MethodGet, "/v1/sandboxes/"+url.PathEscape(sandboxID)+"/upload-keys/"+url.PathEscape(uploadKey), nil, nil, &out, http.StatusOK)
	return out, err
}

func (c *Client) CreateExec(ctx context.Context, sandboxID, opKey string, req SandboxExecRequest) (SandboxExecView, int, string, error) {
	var out SandboxExecView
	status, hdr, err := c.doJSON(ctx, http.MethodPost, "/v1/sandboxes/"+url.PathEscape(sandboxID)+"/execs", map[string]string{
		"Idempotency-Key": opKey,
	}, req, &out, http.StatusAccepted, http.StatusOK)
	loc := ""
	if hdr != nil {
		loc = hdr.Get("Location")
	}
	return out, status, loc, err
}

func (c *Client) GetExec(ctx context.Context, sandboxID, execID string, waitMs int) (SandboxExecView, error) {
	p := "/v1/sandboxes/" + url.PathEscape(sandboxID) + "/execs/" + url.PathEscape(execID)
	if waitMs > 0 {
		p += "?waitMs=" + strconv.Itoa(waitMs)
	}
	var out SandboxExecView
	_, _, err := c.doJSON(ctx, http.MethodGet, p, nil, nil, &out, http.StatusOK)
	return out, err
}

func (c *Client) GetExecByKey(ctx context.Context, sandboxID, opKey string) (SandboxExecView, error) {
	var out SandboxExecView
	_, _, err := c.doJSON(ctx, http.MethodGet, "/v1/sandboxes/"+url.PathEscape(sandboxID)+"/exec-keys/"+url.PathEscape(opKey), nil, nil, &out, http.StatusOK)
	return out, err
}

func (c *Client) KillExec(ctx context.Context, sandboxID, execID string, graceSeconds int) (SandboxExecView, int, error) {
	var out SandboxExecView
	req := SandboxExecKillRequest{GracePeriodSeconds: graceSeconds}
	status, _, err := c.doJSON(ctx, http.MethodPost, "/v1/sandboxes/"+url.PathEscape(sandboxID)+"/execs/"+url.PathEscape(execID)+"/kill", nil, req, &out, http.StatusAccepted, http.StatusOK)
	return out, status, err
}

func (c *Client) GetExecLogSlice(ctx context.Context, sandboxID, execID, stream string, offset, maxBytes int64) (LogSlice, error) {
	var out LogSlice
	q := url.Values{}
	q.Set("stream", stream)
	if offset > 0 {
		q.Set("offset", strconv.FormatInt(offset, 10))
	}
	if maxBytes > 0 {
		q.Set("maxBytes", strconv.FormatInt(maxBytes, 10))
	}
	p := "/v1/sandboxes/" + url.PathEscape(sandboxID) + "/execs/" + url.PathEscape(execID) + "/logs?" + q.Encode()
	req, err := c.newRequest(ctx, http.MethodGet, p, nil)
	if err != nil {
		return out, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, decodeAPIError(resp)
	}
	const maxContractLogSliceBytes int64 = 4 * 1024 * 1024
	readCap := maxContractLogSliceBytes
	if maxBytes > 0 && maxBytes < readCap {
		readCap = maxBytes
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, readCap+1))
	if err != nil {
		return out, fmt.Errorf("read log slice body: %w", err)
	}
	if int64(len(data)) > readCap {
		return out, fmt.Errorf("log slice body exceeded bound %d bytes", readCap)
	}
	out.Stream = resp.Header.Get("X-AP-Stream")
	if out.Stream != stream {
		return out, fmt.Errorf("log slice stream mismatch: got %q want %q", out.Stream, stream)
	}
	out.Source = resp.Header.Get("X-AP-Source")
	if out.Source != "sandbox" {
		return out, fmt.Errorf("log slice X-AP-Source=%q, want sandbox", out.Source)
	}
	out.Offset, err = parseHeaderInt64(resp.Header, "X-AP-Offset")
	if err != nil {
		return out, err
	}
	out.NextOffset, err = parseHeaderInt64(resp.Header, "X-AP-Next-Offset")
	if err != nil {
		return out, err
	}
	out.TotalBytes, err = parseHeaderInt64(resp.Header, "X-AP-Total-Bytes")
	if err != nil {
		return out, err
	}
	out.EmittedBytes, err = parseHeaderInt64(resp.Header, "X-AP-Emitted-Bytes")
	if err != nil {
		return out, err
	}
	out.Truncated, err = parseHeaderBool(resp.Header, "X-AP-Truncated")
	if err != nil {
		return out, err
	}
	out.EOF, err = parseHeaderBool(resp.Header, "X-AP-EOF")
	if err != nil {
		return out, err
	}
	out.SliceSHA256 = resp.Header.Get("X-AP-Slice-SHA256")
	if len(out.SliceSHA256) != 64 {
		return out, fmt.Errorf("invalid X-AP-Slice-SHA256 header %q", out.SliceSHA256)
	}
	if out.Offset != offset {
		return out, fmt.Errorf("log slice offset mismatch: header=%d requested=%d", out.Offset, offset)
	}
	if out.NextOffset != offset+int64(len(data)) {
		return out, fmt.Errorf("log slice length mismatch: body=%d header delta=%d", len(data), out.NextOffset-offset)
	}
	sum := sha256.Sum256(data)
	actualSHA := hex.EncodeToString(sum[:])
	if actualSHA != out.SliceSHA256 {
		return out, fmt.Errorf("log slice sha256 mismatch at offset %d: actual=%s header=%s", offset, actualSHA, out.SliceSHA256)
	}
	out.Data = data
	return out, nil
}

func (c *Client) FetchCompleteLogs(ctx context.Context, sandboxID, execID, stream string, sliceBytes int64) (LogDownloadResult, error) {
	var res LogDownloadResult
	res.Stream = stream
	var offset int64
	const maxSlices = 1024
	for i := 0; i < maxSlices; i++ {
		sl, err := c.GetExecLogSlice(ctx, sandboxID, execID, stream, offset, sliceBytes)
		if err != nil {
			return res, err
		}
		res.Slices++
		res.Data = append(res.Data, sl.Data...)
		res.TotalBytes = sl.TotalBytes
		res.EmittedBytes = sl.EmittedBytes
		res.Truncated = sl.Truncated
		if sl.EOF {
			if sl.NextOffset != sl.TotalBytes {
				return res, fmt.Errorf("log EOF set but nextOffset=%d != totalBytes=%d", sl.NextOffset, sl.TotalBytes)
			}
			return res, nil
		}
		if sl.NextOffset <= offset {
			return res, fmt.Errorf("log pagination stalled at offset %d without EOF", offset)
		}
		offset = sl.NextOffset
	}
	return res, fmt.Errorf("exceeded max log slices (%d) without EOF", maxSlices)
}

// tailCaptureReader keeps the last N bytes read from the underlying stream so
// callers can strictly verify that the multipart closing boundary (--<boundary>--)
// actually arrived on the wire rather than premature EOF.
type tailCaptureReader struct {
	r    io.Reader
	max  int
	tail []byte
}

func (t *tailCaptureReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		if n >= t.max {
			t.tail = append(t.tail[:0], p[n-t.max:n]...)
		} else {
			combined := append(t.tail, p[:n]...)
			if len(combined) > t.max {
				combined = combined[len(combined)-t.max:]
			}
			t.tail = combined
		}
	}
	return n, err
}

// ExportToTemp streams POST /exports into a temporary archive file inside tmpDir,
// strictly validating headers, multipart structure, closing boundary, manifest JSON,
// and archive SHA-256 + byte count. On error, any temporary file is deleted.
func (c *Client) ExportToTemp(ctx context.Context, sandboxID, expectedPodUID string, reqBody SandboxExportRequest, tmpDir string) (ExportDownloadResult, error) {
	var res ExportDownloadResult
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return res, fmt.Errorf("marshal export request: %w", err)
	}
	req, err := c.newRequest(ctx, http.MethodPost, "/v1/sandboxes/"+url.PathEscape(sandboxID)+"/exports", bytes.NewReader(payload))
	if err != nil {
		return res, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "multipart/mixed")

	start := time.Now()
	resp, err := c.streamClient.Do(req)
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()
	res.TTFB = time.Since(start)

	if resp.StatusCode != http.StatusOK {
		return res, decodeAPIError(resp)
	}
	if got := resp.Header.Get("X-AP-Export-Format"); got != "multipart-tar-gzip-v1" {
		return res, fmt.Errorf("unexpected X-AP-Export-Format %q", got)
	}
	if got := resp.Header.Get("X-AP-Source"); got != "sandbox" {
		return res, fmt.Errorf("unexpected X-AP-Source %q", got)
	}
	mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/mixed" || params["boundary"] == "" {
		return res, fmt.Errorf("invalid export Content-Type %q", resp.Header.Get("Content-Type"))
	}
	boundary := params["boundary"]
	closingMarker := []byte("--" + boundary + "--")

	tailReader := &tailCaptureReader{
		r:   resp.Body,
		max: len(closingMarker) + 128,
	}
	br := bufio.NewReaderSize(tailReader, 64*1024)
	mr := multipart.NewReader(br, boundary)

	tmpFile, err := os.CreateTemp(tmpDir, "export-*.tar.gz.tmp")
	if err != nil {
		return res, fmt.Errorf("create export temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		_ = tmpFile.Close()
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	// Part 1: archive
	part1, err := mr.NextPart()
	if err != nil {
		return res, fmt.Errorf("read export archive part: %w", err)
	}
	if cd := part1.Header.Get("Content-Disposition"); cd != "" && !strings.Contains(cd, "archive") {
		return res, fmt.Errorf("unexpected part 1 disposition %q", cd)
	}
	if ct := part1.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "application/gzip") {
		return res, fmt.Errorf("unexpected part 1 content-type %q", ct)
	}
	const maxExportArchiveBytes int64 = 256 * 1024 * 1024
	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmpFile, hasher), io.LimitReader(part1, maxExportArchiveBytes+1))
	if err != nil {
		return res, fmt.Errorf("stream export archive: %w", err)
	}
	if n > maxExportArchiveBytes {
		return res, fmt.Errorf("export archive exceeded bound %d bytes", maxExportArchiveBytes)
	}
	if err := part1.Close(); err != nil {
		return res, fmt.Errorf("close export archive part: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		return res, fmt.Errorf("sync export temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return res, fmt.Errorf("close export temp file: %w", err)
	}

	// Part 2: manifest
	part2, err := mr.NextPart()
	if err != nil {
		return res, fmt.Errorf("read export manifest part: %w", err)
	}
	if ct := part2.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "application/json") {
		return res, fmt.Errorf("unexpected part 2 content-type %q", ct)
	}
	manifestRaw, err := io.ReadAll(io.LimitReader(part2, 16*1024*1024))
	if err != nil {
		return res, fmt.Errorf("read export manifest body: %w", err)
	}
	if err := part2.Close(); err != nil {
		return res, fmt.Errorf("close export manifest part: %w", err)
	}

	// Ensure no unexpected third part AND closing boundary actually arrived.
	if _, err := mr.NextPart(); !errors.Is(err, io.EOF) {
		if err == nil {
			return res, errors.New("unexpected extra part after manifest in multipart export")
		}
		return res, fmt.Errorf("incomplete multipart closing boundary: %w", err)
	}
	// Drain any trailing CRLF after closing boundary and verify closing marker.
	_, _ = io.Copy(io.Discard, io.LimitReader(br, 64))
	if !bytes.Contains(tailReader.tail, closingMarker) {
		return res, errors.New("export stream ended without multipart closing boundary --<boundary>--")
	}

	var manifest SandboxExportManifest
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return res, fmt.Errorf("decode export manifest: %w", err)
	}
	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if err := validateExportManifest(manifest, sandboxID, expectedPodUID, n, actualSHA); err != nil {
		return res, err
	}

	cleanupTmp = false
	res.ArchivePath = tmpPath
	res.ArchiveBytes = n
	res.ArchiveSHA256 = actualSHA
	res.ManifestRaw = manifestRaw
	res.Manifest = manifest
	res.TotalDuration = time.Since(start)
	return res, nil
}

func validateExportManifest(m SandboxExportManifest, sandboxID, expectedPodUID string, archiveBytes int64, archiveSHA256 string) error {
	if m.ManifestVersion != "v1" {
		return fmt.Errorf("unexpected manifestVersion %q", m.ManifestVersion)
	}
	if !m.Complete {
		return errors.New("export manifest complete=false")
	}
	if m.Source != "sandbox" {
		return fmt.Errorf("unexpected manifest source %q", m.Source)
	}
	if m.SandboxID != sandboxID {
		return fmt.Errorf("manifest sandboxId=%q != expected %q", m.SandboxID, sandboxID)
	}
	if expectedPodUID != "" && m.PodUID != expectedPodUID {
		return fmt.Errorf("manifest podUid=%q != expected %q", m.PodUID, expectedPodUID)
	}
	if m.PodUID == "" {
		return errors.New("manifest podUid is empty")
	}
	if m.ArchiveBytes != archiveBytes {
		return fmt.Errorf("manifest archiveBytes=%d != actual %d", m.ArchiveBytes, archiveBytes)
	}
	if m.ArchiveSHA256 != archiveSHA256 {
		return fmt.Errorf("manifest archiveSha256=%s != actual %s", m.ArchiveSHA256, archiveSHA256)
	}
	if m.EntryCount != len(m.Entries) {
		return fmt.Errorf("manifest entryCount=%d != len(entries)=%d", m.EntryCount, len(m.Entries))
	}
	return nil
}

func parseHeaderInt64(h http.Header, key string) (int64, error) {
	raw := strings.TrimSpace(h.Get(key))
	if raw == "" {
		return 0, fmt.Errorf("missing required header %s", key)
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid integer header %s=%q: %w", key, raw, err)
	}
	return v, nil
}

func parseHeaderBool(h http.Header, key string) (bool, error) {
	raw := strings.TrimSpace(h.Get(key))
	switch raw {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean header %s=%q", key, raw)
	}
}
