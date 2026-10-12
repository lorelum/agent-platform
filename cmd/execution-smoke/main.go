// Command execution-smoke submits one execution through the control-plane
// public execution API, polls it to settlement, verifies the artifact digest,
// and prints the termination fact, delivery status and last assistant text as
// separate lines. It is standard-library only and imports no repository code.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	tokenEnv     = "AP_EXECUTION_TOKEN"
	promptPath   = "inputs/prompt.md"
	maxRequests  = 10
	pollInterval = 2 * time.Second
	settleGrace  = 2 * time.Minute // local poll bound beyond the execution deadline
	httpTimeout  = 30 * time.Second
	maxJSONBytes = 1 << 20
)

var errUnsettled = errors.New("execution not settled within local poll bound")

type config struct {
	BaseURL     string
	Token       string
	Environment string
	Protocol    string
	Model       string
	Prompt      string
	TimeoutSec  int
	CancelAfter time.Duration // 0 disables the single cancel
	poll        time.Duration
	grace       time.Duration
}

// startRequest carries only the fields this tool sends; the control-plane rejects unknown fields.
type startRequest struct {
	Environment    string   `json:"environment"`
	Protocols      []string `json:"protocols"`
	Models         []string `json:"models"`
	MaxRequests    int      `json:"maxRequests"`
	MaxConcurrent  int      `json:"maxConcurrent"`
	Protocol       string   `json:"protocol"`
	Model          string   `json:"model"`
	PromptFile     string   `json:"promptFile"`
	TimeoutSeconds int      `json:"timeoutSeconds"`
}

type execution struct {
	ID          string       `json:"id"`
	State       string       `json:"state"`
	Termination *termination `json:"termination"`
	Artifact    artifact     `json:"artifact"`
}

type termination struct {
	Source    string `json:"source"`
	Reason    string `json:"reason"`
	ExitCode  *int   `json:"exitCode"`
	Signal    string `json:"signal"`
	OOMKilled bool   `json:"oomKilled"`
}

type artifact struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
	SHA256 string `json:"sha256"`
}

// delivery is the artifact outcome. Verified means the digest matched and the event log was read.
type delivery struct {
	Status   string
	Verified bool
	Text     string
	HasText  bool
}

type report struct {
	Key      string
	Record   *execution
	Delivery delivery
}

// ok is the tool verdict: Pi exited 0 and the verified log ends in assistant text.
// It does not establish that the model task itself succeeded.
func (r report) ok() bool {
	if r.Record == nil || r.Record.Termination == nil {
		return false
	}
	t := r.Record.Termination
	return t.Reason == "exited" && t.ExitCode != nil && *t.ExitCode == 0 && r.Delivery.Verified && r.Delivery.HasText
}

// apiError is a non-2xx response reduced to its machine code; the body is never printed.
type apiError struct {
	Op     string
	Status int
	Code   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s: HTTP %d %s", e.Op, e.Status, e.Code)
}

func main() {
	cfg, err := parseConfig(os.Args[1:], os.Getenv(tokenEnv))
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(2)
	}
	rep, err := run(context.Background(), cfg)
	printReport(os.Stdout, rep)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if !rep.ok() {
		os.Exit(1)
	}
}

func parseConfig(args []string, token string) (config, error) {
	var c config
	fs := flag.NewFlagSet("execution-smoke", flag.ContinueOnError)
	fs.StringVar(&c.BaseURL, "base-url", "", "control-plane base URL")
	fs.StringVar(&c.Environment, "environment", "", "admitted environment name")
	fs.StringVar(&c.Protocol, "protocol", "", "responses | chat | messages")
	fs.StringVar(&c.Model, "model", "", "model id")
	fs.StringVar(&c.Prompt, "prompt", "", "prompt text")
	fs.IntVar(&c.TimeoutSec, "timeout", 300, "execution deadline in seconds (1-3600)")
	fs.DurationVar(&c.CancelAfter, "cancel-after", 0, "send one cancel after this duration; 0 disables")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	required := []struct{ name, value string }{
		{"base-url", c.BaseURL}, {"environment", c.Environment}, {"protocol", c.Protocol},
		{"model", c.Model}, {"prompt", c.Prompt},
	}
	for _, r := range required {
		if r.value == "" {
			return config{}, fmt.Errorf("-%s is required", r.name)
		}
	}
	if token == "" {
		return config{}, fmt.Errorf("%s is required", tokenEnv)
	}
	c.Token = token
	c.poll = pollInterval
	c.grace = settleGrace
	return c, nil
}

// run submits once (no retry), settles the execution, then delivers the artifact.
// The report is returned even on error so the caller can show the last observed state.
func run(ctx context.Context, cfg config) (report, error) {
	key, err := newKey()
	if err != nil {
		return report{}, err
	}
	rep := report{Key: key}
	body, ctype, err := buildForm(cfg)
	if err != nil {
		return rep, err
	}
	c := &client{base: strings.TrimRight(cfg.BaseURL, "/"), token: cfg.Token, hc: newHTTPClient()}
	start := time.Now()
	resp, err := c.call(ctx, "start", http.MethodPost, "/v1/executions", body, ctype, key)
	if err != nil {
		return rep, err
	}
	rec, err := decodeExecution("start", resp)
	if err != nil {
		return rep, err
	}
	rec, err = c.settle(ctx, cfg, rec, start)
	rep.Record = &rec
	if err != nil {
		return rep, err
	}
	rep.Delivery, err = c.deliver(ctx, rec)
	return rep, err
}

// settle polls at a fixed interval until the record is terminated with a concluded
// artifact state. It sends one cancel once CancelAfter has elapsed and stops locally
// at timeout + grace, returning the last observed record.
func (c *client) settle(ctx context.Context, cfg config, rec execution, start time.Time) (execution, error) {
	deadline := start.Add(time.Duration(cfg.TimeoutSec)*time.Second + cfg.grace)
	cancelled := false
	for !settled(rec) {
		if cfg.CancelAfter > 0 && !cancelled && time.Since(start) >= cfg.CancelAfter {
			cancelled = true
			next, err := c.cancel(ctx, rec.ID)
			if err != nil {
				return rec, err
			}
			rec = next
			continue
		}
		if !time.Now().Before(deadline) {
			return rec, errUnsettled
		}
		select {
		case <-ctx.Done():
			return rec, ctx.Err()
		case <-time.After(cfg.poll):
		}
		next, err := c.get(ctx, rec.ID)
		if err != nil {
			return rec, err
		}
		rec = next
	}
	return rec, nil
}

// settled reports whether the record is final. A not_collected artifact means the
// collection verdict is still pending, so the record is not yet settled.
func settled(e execution) bool {
	return e.State == "terminated" && !(e.Artifact.State == "unavailable" && e.Artifact.Reason == "not_collected")
}

type client struct {
	base  string
	token string
	hc    *http.Client
}

func newHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// Without connection reuse the stdlib cannot replay a POST on a dead keep-alive
	// connection; such a replay would be an unrequested retry of the start call.
	tr.DisableKeepAlives = true
	return &http.Client{Timeout: httpTimeout, Transport: tr}
}

// call returns a 2xx response (caller closes the body) or an *apiError for any other status.
func (c *client) call(ctx context.Context, op, method, path string, body io.Reader, contentType, key string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, &apiError{Op: op, Status: resp.StatusCode, Code: errorCode(resp.Body)}
	}
	return resp, nil
}

func (c *client) get(ctx context.Context, id string) (execution, error) {
	resp, err := c.call(ctx, "get", http.MethodGet, "/v1/executions/"+id, nil, "", "")
	if err != nil {
		return execution{}, err
	}
	return decodeExecution("get", resp)
}

func (c *client) cancel(ctx context.Context, id string) (execution, error) {
	resp, err := c.call(ctx, "cancel", http.MethodPost, "/v1/executions/"+id+"/cancel", nil, "", "")
	if err != nil {
		return execution{}, err
	}
	return decodeExecution("cancel", resp)
}

func decodeExecution(op string, resp *http.Response) (execution, error) {
	defer resp.Body.Close()
	var e execution
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBytes)).Decode(&e); err != nil {
		return execution{}, fmt.Errorf("%s: decode response: %w", op, err)
	}
	return e, nil
}

// errorCode extracts error.code from an ErrorResponse; anything else yields "".
func errorCode(body io.Reader) string {
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(body, maxJSONBytes)).Decode(&env); err != nil {
		return ""
	}
	return env.Error.Code
}

// buildForm encodes the multipart body in contract order: request (JSON), then input (tar.gz).
func buildForm(cfg config) (*bytes.Buffer, string, error) {
	input, err := promptPackage(cfg.Prompt)
	if err != nil {
		return nil, "", err
	}
	req := startRequest{
		Environment:    cfg.Environment,
		Protocols:      []string{cfg.Protocol},
		Models:         []string{cfg.Model},
		MaxRequests:    maxRequests,
		MaxConcurrent:  1,
		Protocol:       cfg.Protocol,
		Model:          cfg.Model,
		PromptFile:     promptPath,
		TimeoutSeconds: cfg.TimeoutSec,
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	hdr := textproto.MIMEHeader{}
	hdr.Set("Content-Disposition", `form-data; name="request"`)
	hdr.Set("Content-Type", "application/json")
	pw, err := mw.CreatePart(hdr)
	if err != nil {
		return nil, "", fmt.Errorf("multipart request part: %w", err)
	}
	if err := json.NewEncoder(pw).Encode(req); err != nil {
		return nil, "", fmt.Errorf("multipart request part: %w", err)
	}
	hdr = textproto.MIMEHeader{}
	hdr.Set("Content-Disposition", `form-data; name="input"; filename="input.tar.gz"`)
	hdr.Set("Content-Type", "application/gzip")
	if pw, err = mw.CreatePart(hdr); err != nil {
		return nil, "", fmt.Errorf("multipart input part: %w", err)
	}
	if _, err := pw.Write(input); err != nil {
		return nil, "", fmt.Errorf("multipart input part: %w", err)
	}
	if err := mw.Close(); err != nil {
		return nil, "", fmt.Errorf("multipart close: %w", err)
	}
	return &buf, mw.FormDataContentType(), nil
}

// promptPackage builds the minimal input package: one regular file at promptPath.
func promptPackage(prompt string) ([]byte, error) {
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: promptPath, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(prompt))}); err != nil {
		return nil, fmt.Errorf("input package: %w", err)
	}
	if _, err := tw.Write([]byte(prompt)); err != nil {
		return nil, fmt.Errorf("input package: %w", err)
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("input package: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("input package: %w", err)
	}
	return raw.Bytes(), nil
}

// newKey returns a fresh idempotency key per invocation; it is never persisted.
func newKey() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("idempotency key: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func printReport(w io.Writer, r report) {
	id := "-"
	if r.Record != nil && r.Record.ID != "" {
		id = r.Record.ID
	}
	status := r.Delivery.Status
	if status == "" {
		status = "not attempted"
	}
	assistant := "(no assistant text)"
	if r.Delivery.HasText {
		assistant = strconv.Quote(r.Delivery.Text)
	}
	result := "not ok"
	if r.ok() {
		result = "ok"
	}
	fmt.Fprintf(w, "execution: %s\nidempotency-key: %s\ntermination: %s\ndelivery: %s\nassistant: %s\nresult: %s\n",
		id, r.Key, termFact(r.Record), status, assistant, result)
}

func termFact(e *execution) string {
	switch {
	case e == nil:
		return "not observed"
	case e.Termination == nil:
		return "not terminated (state=" + e.State + ")"
	}
	t := e.Termination
	exit := "-"
	if t.ExitCode != nil {
		exit = strconv.Itoa(*t.ExitCode)
	}
	return fmt.Sprintf("reason=%s source=%s exitCode=%s signal=%q oomKilled=%t", t.Reason, t.Source, exit, t.Signal, t.OOMKilled)
}
