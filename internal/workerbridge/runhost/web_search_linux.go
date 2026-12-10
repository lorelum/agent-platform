//go:build linux

package runhost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

// The bridge owns the destination. Search terms and links in the response are data.
var searxClient = &http.Client{Timeout: 12 * time.Second, Transport: &http.Transport{IdleConnTimeout: 30 * time.Second}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func executeWebSearch(ctx context.Context, reply runnerToolReply, raw json.RawMessage) runnerToolReply {
	var args struct {
		Query       string   `json:"query"`
		Recency     string   `json:"recency"`
		Limit       *float64 `json:"limit"`
		NumResults  *float64 `json:"num_search_results"`
		MaxTokens   *float64 `json:"max_tokens"`
		Temperature *float64 `json:"temperature"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	reply.Error = wire.RunCommandInvalid
	if dec.Decode(&args) != nil || strings.TrimSpace(args.Query) == "" || len(args.Query) > 8192 {
		return reply
	}
	recency := args.Recency
	switch recency {
	case "week":
		recency = "month"
	case "", "day", "month", "year":
	default:
		return reply
	}
	limit := 10
	n := args.NumResults
	if n == nil {
		n = args.Limit
	}
	if n != nil {
		limit = int(max(1, min(20, *n)))
	}
	endpoint := os.Getenv("SEARXNG_ENDPOINT")
	if endpoint == "" {
		endpoint = "http://ap-searxng:8080"
	}
	reply.Error = "web_search_provider_unavailable"
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return reply
	}
	u = u.JoinPath("search")
	q := url.Values{"format": {"json"}, "q": {args.Query}}
	if recency != "" {
		q.Set("time_range", recency)
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return reply
	}
	req.Header.Set("Accept", "application/json")
	resp, err := searxClient.Do(req)
	if err != nil {
		return reply
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return reply
	}
	const maxBody = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(data) > maxBody {
		return reply
	}
	var page struct {
		Results      []struct{ Title, URL, Content, Snippet string } `json:"results"`
		Unresponsive []json.RawMessage                               `json:"unresponsive_engines"`
	}
	if json.Unmarshal(data, &page) != nil || page.Results == nil {
		return reply
	}
	var text strings.Builder
	count := 0
	for _, hit := range page.Results {
		link, err := url.Parse(hit.URL)
		if err != nil || link.Hostname() == "" || (link.Scheme != "https" && link.Scheme != "http") || link.User != nil {
			continue
		}
		snippet := hit.Content
		if snippet == "" {
			snippet = hit.Snippet
		}
		fmt.Fprintf(&text, "%d. %s\n%s\n%s\n", count+1, hit.Title, hit.URL, snippet)
		count++
		if count == limit {
			break
		}
	}
	if count == 0 {
		if len(page.Unresponsive) > 0 {
			return reply
		}
		text.WriteString("No search results.")
	}
	output, _ := json.Marshal(map[string]any{"result": map[string]any{"content": []map[string]string{{"type": "text", "text": text.String()}}, "details": map[string]any{"provider": "searxng", "resultCount": count}}})
	reply.Result = string(output)
	reply.Error = ""
	return reply
}
