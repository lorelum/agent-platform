//go:build linux

package runhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

const (
	defaultWebSearchConfigFile = "/etc/worker-bridge/web-search/config.json"
	webSearchConfigMaxBytes    = 32 << 10
	webSearchMaxProviders      = 8
	webSearchMaxBodyBytes      = 1 << 20
	webFetchMaxBodyBytes       = 2 << 20
	webFetchDefaultMaxChars    = 32000
	webFetchMinMaxChars        = 1000
	webFetchMaxMaxChars        = 64000
	webFetchMaxURLLen          = 2048
	exaHighlightMaxChars       = 1200
	exaFetchTruncationHeadroom = 64

	tavilyDefaultBaseURL = "https://api.tavily.com"
	exaDefaultBaseURL    = "https://api.exa.ai"

	webSearchUnavailableError = "web_search_provider_unavailable"
	webFetchUnavailableError  = "web_fetch_provider_unavailable"
)

// webSearchConfigFile is overridden in tests to inject temporary provider configs.
var webSearchConfigFile = defaultWebSearchConfigFile

// The bridge owns the destination. Search terms, target URLs, and returned content are untrusted data.
var webClient = &http.Client{
	Timeout:       12 * time.Second,
	Transport:     &http.Transport{IdleConnTimeout: 30 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type webProvider struct {
	name   string
	apiKey string
	base   *url.URL
}

type webSearchHit struct {
	Title   string
	URL     string
	Snippet string
}

var errInvalidWebConfig = errors.New("invalid web search config")

func loadWebProviders(path string) ([]webProvider, error) {
	raw, err := mcpReadBounded(path, webSearchConfigMaxBytes)
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Providers []struct {
			Provider string `json:"provider"`
			APIKey   string `json:"apiKey"`
			Endpoint string `json:"endpoint,omitempty"`
		} `json:"providers"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errInvalidWebConfig
	}
	if len(cfg.Providers) == 0 || len(cfg.Providers) > webSearchMaxProviders {
		return nil, errInvalidWebConfig
	}
	providers := make([]webProvider, 0, len(cfg.Providers))
	for _, entry := range cfg.Providers {
		var defaultEndpoint string
		switch entry.Provider {
		case "tavily":
			defaultEndpoint = tavilyDefaultBaseURL
		case "exa":
			defaultEndpoint = exaDefaultBaseURL
		default:
			return nil, errInvalidWebConfig
		}
		key := strings.TrimSpace(entry.APIKey)
		if key == "" {
			return nil, errInvalidWebConfig
		}
		endpoint := strings.TrimSpace(entry.Endpoint)
		if endpoint == "" {
			endpoint = defaultEndpoint
		}
		base, err := parseProviderEndpoint(endpoint)
		if err != nil {
			return nil, err
		}
		providers = append(providers, webProvider{name: entry.Provider, apiKey: key, base: base})
	}
	return providers, nil
}

func parseProviderEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errInvalidWebConfig
	}
	switch u.Scheme {
	case "https":
		return u, nil
	case "http":
		if isLoopbackHost(u.Hostname()) {
			return u, nil
		}
		return nil, errInvalidWebConfig
	default:
		return nil, errInvalidWebConfig
	}
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.IsLoopback()
}

func validPublicFetchURL(raw string) bool {
	if raw == "" || len(raw) > webFetchMaxURLLen {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !addr.IsGlobalUnicast() || addr.IsPrivate() {
			return false
		}
	}
	return true
}

func executeWebSearch(ctx context.Context, reply runnerToolReply, raw json.RawMessage) runnerToolReply {
	var args struct {
		Query      string   `json:"query"`
		Recency    string   `json:"recency"`
		Limit      *float64 `json:"limit"`
		NumResults *float64 `json:"num_search_results"`
	}
	reply.Error = wire.RunCommandInvalid
	if json.Unmarshal(raw, &args) != nil || strings.TrimSpace(args.Query) == "" || len(args.Query) > 8192 {
		return reply
	}
	switch args.Recency {
	case "", "day", "week", "month", "year":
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
	reply.Error = webSearchUnavailableError
	providers, err := loadWebProviders(webSearchConfigFile)
	if err != nil {
		return reply
	}
	for _, p := range providers {
		if ctx.Err() != nil {
			return reply
		}
		var hits []webSearchHit
		var ok bool
		switch p.name {
		case "tavily":
			hits, ok = searchTavily(ctx, p, args.Query, args.Recency, limit)
		case "exa":
			hits, ok = searchExa(ctx, p, args.Query, args.Recency, limit)
		}
		if !ok {
			continue
		}
		var text strings.Builder
		count := 0
		for _, hit := range hits {
			link, err := url.Parse(hit.URL)
			if err != nil || link.Hostname() == "" || (link.Scheme != "https" && link.Scheme != "http") || link.User != nil {
				continue
			}
			fmt.Fprintf(&text, "%d. %s\n%s\n%s\n", count+1, hit.Title, hit.URL, hit.Snippet)
			count++
			if count == limit {
				break
			}
		}
		if count == 0 {
			text.WriteString("No search results.")
		}
		output, _ := json.Marshal(map[string]any{
			"result": map[string]any{
				"content": []map[string]string{{"type": "text", "text": text.String()}},
				"details": map[string]any{"provider": p.name, "resultCount": count},
			},
		})
		reply.Result = string(output)
		reply.Error = ""
		return reply
	}
	return reply
}

func executeWebFetch(ctx context.Context, reply runnerToolReply, raw json.RawMessage) runnerToolReply {
	var args struct {
		URL      string   `json:"url"`
		MaxChars *float64 `json:"max_chars"`
	}
	reply.Error = wire.RunCommandInvalid
	if json.Unmarshal(raw, &args) != nil {
		return reply
	}
	targetURL := strings.TrimSpace(args.URL)
	if !validPublicFetchURL(targetURL) {
		return reply
	}
	maxChars := webFetchDefaultMaxChars
	if args.MaxChars != nil {
		maxChars = int(max(float64(webFetchMinMaxChars), min(float64(webFetchMaxMaxChars), *args.MaxChars)))
	}
	reply.Error = webFetchUnavailableError
	providers, err := loadWebProviders(webSearchConfigFile)
	if err != nil {
		return reply
	}
	for _, p := range providers {
		if ctx.Err() != nil {
			return reply
		}
		var title, content string
		var ok bool
		switch p.name {
		case "tavily":
			title, content, ok = fetchTavily(ctx, p, targetURL)
		case "exa":
			title, content, ok = fetchExa(ctx, p, targetURL, maxChars)
		}
		if !ok {
			continue
		}
		content, truncated := truncateRunes(content, maxChars)
		var text strings.Builder
		if title != "" {
			fmt.Fprintf(&text, "# %s\n", title)
		}
		fmt.Fprintf(&text, "URL: %s\n\n%s", targetURL, content)
		if truncated {
			text.WriteString("\n\n[Truncated]")
		}
		output, _ := json.Marshal(map[string]any{
			"result": map[string]any{
				"content": []map[string]string{{"type": "text", "text": text.String()}},
				"details": map[string]any{"provider": p.name, "url": targetURL, "truncated": truncated},
			},
		})
		reply.Result = string(output)
		reply.Error = ""
		return reply
	}
	return reply
}

func postProviderJSON(ctx context.Context, p webProvider, path string, payload any, maxBody int64) ([]byte, bool) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, false
	}
	target := p.base.JoinPath(path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	switch p.name {
	case "tavily":
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	case "exa":
		req.Header.Set("x-api-key", p.apiKey)
	}
	resp, err := webClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || int64(len(data)) > maxBody {
		return nil, false
	}
	return data, true
}

func searchTavily(ctx context.Context, p webProvider, query, recency string, limit int) ([]webSearchHit, bool) {
	payload := map[string]any{
		"query":        query,
		"max_results":  limit,
		"search_depth": "basic",
	}
	if recency != "" {
		payload["time_range"] = recency
	}
	data, ok := postProviderJSON(ctx, p, "search", payload, webSearchMaxBodyBytes)
	if !ok {
		return nil, false
	}
	var page struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if json.Unmarshal(data, &page) != nil || page.Results == nil {
		return nil, false
	}
	hits := make([]webSearchHit, 0, len(page.Results))
	for _, r := range page.Results {
		hits = append(hits, webSearchHit{Title: r.Title, URL: r.URL, Snippet: r.Content})
	}
	return hits, true
}

func searchExa(ctx context.Context, p webProvider, query, recency string, limit int) ([]webSearchHit, bool) {
	payload := map[string]any{
		"query":      query,
		"numResults": limit,
		"type":       "auto",
		"contents": map[string]any{
			"highlights": map[string]any{"maxCharacters": exaHighlightMaxChars},
		},
	}
	if start := exaStartPublishedDate(recency, time.Now().UTC()); start != "" {
		payload["startPublishedDate"] = start
	}
	data, ok := postProviderJSON(ctx, p, "search", payload, webSearchMaxBodyBytes)
	if !ok {
		return nil, false
	}
	var page struct {
		Results []struct {
			Title      string   `json:"title"`
			URL        string   `json:"url"`
			Highlights []string `json:"highlights"`
			Text       string   `json:"text"`
		} `json:"results"`
	}
	if json.Unmarshal(data, &page) != nil || page.Results == nil {
		return nil, false
	}
	hits := make([]webSearchHit, 0, len(page.Results))
	for _, r := range page.Results {
		snippet := strings.TrimSpace(strings.Join(r.Highlights, "\n"))
		if snippet == "" {
			snippet = strings.TrimSpace(r.Text)
		}
		hits = append(hits, webSearchHit{Title: r.Title, URL: r.URL, Snippet: snippet})
	}
	return hits, true
}

func exaStartPublishedDate(recency string, now time.Time) string {
	switch recency {
	case "day":
		return now.Add(-24 * time.Hour).Format(time.RFC3339)
	case "week":
		return now.Add(-7 * 24 * time.Hour).Format(time.RFC3339)
	case "month":
		return now.Add(-30 * 24 * time.Hour).Format(time.RFC3339)
	case "year":
		return now.Add(-365 * 24 * time.Hour).Format(time.RFC3339)
	default:
		return ""
	}
}

func fetchTavily(ctx context.Context, p webProvider, targetURL string) (string, string, bool) {
	payload := map[string]any{
		"urls":            []string{targetURL},
		"extract_depth":   "basic",
		"format":          "markdown",
		"include_images":  false,
		"include_favicon": false,
	}
	data, ok := postProviderJSON(ctx, p, "extract", payload, webFetchMaxBodyBytes)
	if !ok {
		return "", "", false
	}
	var page struct {
		Results []struct {
			URL        string `json:"url"`
			RawContent string `json:"raw_content"`
		} `json:"results"`
	}
	if json.Unmarshal(data, &page) != nil {
		return "", "", false
	}
	for _, r := range page.Results {
		if text := strings.TrimSpace(r.RawContent); text != "" {
			return "", text, true
		}
	}
	return "", "", false
}

func fetchExa(ctx context.Context, p webProvider, targetURL string, maxChars int) (string, string, bool) {
	payload := map[string]any{
		"urls": []string{targetURL},
		// Request slightly above maxChars so server-side truncation still triggers local rune slicing and [Truncated].
		"text": map[string]any{"maxCharacters": maxChars + exaFetchTruncationHeadroom},
	}
	data, ok := postProviderJSON(ctx, p, "contents", payload, webFetchMaxBodyBytes)
	if !ok {
		return "", "", false
	}
	var page struct {
		Results []struct {
			URL   string `json:"url"`
			Title string `json:"title"`
			Text  string `json:"text"`
		} `json:"results"`
	}
	if json.Unmarshal(data, &page) != nil {
		return "", "", false
	}
	for _, r := range page.Results {
		if text := strings.TrimSpace(r.Text); text != "" {
			return strings.TrimSpace(r.Title), text, true
		}
	}
	return "", "", false
}

func truncateRunes(s string, maxRunes int) (string, bool) {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s, false
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i], true
		}
		count++
	}
	return s, false
}
