package omp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	discoveryTimeout   = 15 * time.Second
	discoveryMaxBytes  = 1 << 20
	discoveryMaxModels = 500
	discoveryUserAgent = "agent-platform-omp-discovery/1"
)

var (
	ErrDiscovery        = errors.New("omp: provider discovery failed")
	ErrDiscoveryTimeout = errors.New("omp: provider discovery timed out")
)

// Provider is one keyed entry of the native models.yml providers mapping.
type Provider struct {
	ID      string
	BaseURL string
	API     string
	APIKey  string
	Headers map[string]string
}

// Providers parses providers from real (unmasked) models.yml content.
func Providers(raw string) ([]Provider, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("%w: models.yml is empty", ErrInvalid)
	}
	doc, err := parseDocument(raw)
	if err != nil {
		return nil, err
	}
	return providersFromDocument(doc.Content[0])
}

func providersFromDocument(root *yaml.Node) ([]Provider, error) {
	var mapping *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "providers" {
			mapping = root.Content[i+1]
			break
		}
	}
	if mapping == nil {
		return nil, nil
	}
	if mapping.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%w: providers must be a mapping", ErrInvalid)
	}
	providers := make([]Provider, 0, len(mapping.Content)/2)
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key, entry := mapping.Content[i], mapping.Content[i+1]
		if strings.TrimSpace(key.Value) == "" {
			return nil, fmt.Errorf("%w: provider key must not be empty", ErrInvalid)
		}
		if entry.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("%w: provider entries must be mappings", ErrInvalid)
		}
		provider := Provider{ID: key.Value}
		for j := 0; j+1 < len(entry.Content); j += 2 {
			field, value := entry.Content[j].Value, entry.Content[j+1]
			switch field {
			case "baseUrl":
				provider.BaseURL = scalarValue(value)
			case "api":
				provider.API = scalarValue(value)
			case "apiKey":
				provider.APIKey = scalarValue(value)
			case "headers":
				if value.Kind != yaml.MappingNode {
					return nil, fmt.Errorf("%w: provider headers must be a mapping", ErrInvalid)
				}
				provider.Headers = make(map[string]string, len(value.Content)/2)
				for k := 0; k+1 < len(value.Content); k += 2 {
					provider.Headers[value.Content[k].Value] = scalarValue(value.Content[k+1])
				}
			}
		}
		providers = append(providers, provider)
	}
	return providers, nil
}

func scalarValue(node *yaml.Node) string {
	if node.Kind != yaml.ScalarNode {
		return ""
	}
	return strings.TrimSpace(node.Value)
}

// DiscoverModels performs one bounded direct request to the configured provider.
// It never follows redirects, never uses the platform gateway and never returns
// upstream bodies or credential values in errors.
func DiscoverModels(ctx context.Context, modelsYAML, providerID string) (string, []string, error) {
	providers, err := Providers(modelsYAML)
	if err != nil {
		return "", nil, err
	}
	if len(providers) == 0 {
		return "", nil, fmt.Errorf("%w: no providers configured", ErrInvalid)
	}
	provider := providers[0]
	if strings.TrimSpace(providerID) != "" {
		found := false
		for _, candidate := range providers {
			if candidate.ID == providerID {
				provider, found = candidate, true
				break
			}
		}
		if !found {
			return "", nil, fmt.Errorf("%w: provider %q not found", ErrInvalid, providerID)
		}
	}
	endpoint, err := modelsEndpoint(provider.BaseURL)
	if err != nil {
		return "", nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", nil, fmt.Errorf("%w: invalid provider request", ErrInvalid)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", discoveryUserAgent)
	if provider.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+provider.APIKey)
	}
	for key, value := range provider.Headers {
		request.Header.Set(key, value)
	}
	client := &http.Client{
		Timeout: discoveryTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		var netErr interface{ Timeout() bool }
		if errors.As(err, &netErr) && netErr.Timeout() || errors.Is(err, context.DeadlineExceeded) {
			return "", nil, fmt.Errorf("%w: %s", ErrDiscoveryTimeout, provider.ID)
		}
		// Deliberately drop the wrapped error: it can contain the provider URL
		// with credentials in userinfo or transport diagnostics.
		return "", nil, fmt.Errorf("%w: provider %s unreachable", ErrDiscovery, provider.ID)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return "", nil, fmt.Errorf("%w: provider %s returned HTTP %d", ErrDiscovery, provider.ID, response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, discoveryMaxBytes+1))
	if err != nil {
		return "", nil, fmt.Errorf("%w: provider %s response unreadable", ErrDiscovery, provider.ID)
	}
	if len(body) > discoveryMaxBytes {
		return "", nil, fmt.Errorf("%w: provider %s response too large", ErrDiscovery, provider.ID)
	}
	models, err := parseModelIDs(body)
	if err != nil {
		return "", nil, fmt.Errorf("%w: provider %s response invalid", ErrDiscovery, provider.ID)
	}
	return provider.ID, models, nil
}

// modelsEndpoint validates the configured provider address and appends /models.
// Only absolute http(s) URLs without userinfo, query or fragment are accepted.
func modelsEndpoint(baseURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%w: provider baseUrl must be an absolute http(s) URL without credentials, query or fragment", ErrInvalid)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("%w: provider baseUrl scheme must be http or https", ErrInvalid)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/models"
	return u.String(), nil
}

func parseModelIDs(body []byte) ([]string, error) {
	var document struct {
		Data   []json.RawMessage `json:"data"`
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, err
	}
	entries := document.Data
	if len(entries) == 0 {
		entries = document.Models
	}
	ids := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		var id string
		if err := json.Unmarshal(entry, &id); err != nil {
			var object struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			if err := json.Unmarshal(entry, &object); err != nil {
				continue
			}
			id = object.ID
			if id == "" {
				id = object.Name
			}
		}
		id = strings.TrimSpace(id)
		if id == "" || len(ids) >= discoveryMaxModels {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}
