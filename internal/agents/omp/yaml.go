// Package omp owns native OMP configuration semantics: the dual YAML documents,
// credential redaction/projection and bounded provider model discovery.
//
// Platform storage never receives credential values. Only the redacted YAML text
// and a SHA-256 of the exact accepted bytes are persisted; plaintext credentials
// live exclusively in cluster Secrets (ADR 0031).
package omp

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Framework is the OMP agent asset identifier used in resident combinations.
const Framework = "omp"

// RedactionSentinel replaces credential values in stored/returned YAML. A value
// equal to this sentinel on save preserves the previously stored value for the
// same YAML path; a sentinel without a stored value is rejected.
const RedactionSentinel = "__AGENTPLATFORM_REDACTED__"

var (
	ErrInvalid                = errors.New("omp: invalid configuration")
	ErrPlatformCredential     = errors.New("omp: platform credentials must not be stored in config.yml")
	ErrUnknownSentinel        = errors.New("omp: unknown redaction sentinel")
	ErrCredentialsUnavailable = errors.New("omp: credentials unavailable")
)

// credentialKeys are the YAML keys whose scalar values are credentials. Values of
// a mapping named "headers" are credentials regardless of their key names.
// Small fixed string lookup table: Record semantics, never a dynamic set.
var credentialKeys = map[string]struct{}{
	"api_key": {}, "apikey": {}, "authorization": {}, "token": {},
	"auth_token": {}, "bearer_token": {}, "access_key": {},
	"password": {}, "secret": {}, "client_secret": {}, "access_token": {},
	"refresh_token": {}, "secret_key": {}, "api_secret": {},
	"secret_access_key": {},
}

func normalizedKey(key string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(key), "-", "_"))
}

func isCredentialKey(key string) bool {
	_, ok := credentialKeys[normalizedKey(key)]
	return ok
}

func isHeadersKey(key string) bool { return normalizedKey(key) == "headers" }

// parseDocument decodes one YAML document and preserves its node tree so callers
// can edit only credential values while keeping all other fields and comments.
func parseDocument(raw string) (*yaml.Node, error) {
	var doc yaml.Node
	decoder := yaml.NewDecoder(strings.NewReader(raw))
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("%w: expected exactly one YAML document", ErrInvalid)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil, fmt.Errorf("%w: expected a single YAML document", ErrInvalid)
	}
	if doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%w: top-level document must be a mapping", ErrInvalid)
	}
	if err := checkDuplicateKeys(doc.Content[0]); err != nil {
		return nil, err
	}
	return &doc, nil
}

// checkDuplicateKeys rejects ambiguous mappings (yaml.v3 parses them but native
// readers would silently keep the last value).
func checkDuplicateKeys(node *yaml.Node) error {
	switch node.Kind {
	case yaml.MappingNode:
		seen := make(map[string]struct{}, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind != yaml.ScalarNode {
				return fmt.Errorf("%w: mapping keys must be scalars", ErrInvalid)
			}
			if _, duplicate := seen[key.Value]; duplicate {
				return fmt.Errorf("%w: duplicate key %q", ErrInvalid, key.Value)
			}
			seen[key.Value] = struct{}{}
			if err := checkDuplicateKeys(node.Content[i+1]); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if err := checkDuplicateKeys(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// credentialVisitor receives every credential scalar with a stable YAML path
// such as providers.main.apiKey or providers.backup.headers.Authorization.
type credentialVisitor func(path string, value *yaml.Node) error

// walkCredentials visits credential values in document order, including
// provider-level, model-level and modelOverrides headers. It refuses aliases
// in credential positions because editing an anchor would silently change other
// references.
func walkCredentials(node *yaml.Node, path string, visit credentialVisitor) error {
	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			keyName := key.Value
			childPath := joinPath(path, keyName)
			if isCredentialKey(keyName) {
				if err := visit(childPath, value); err != nil {
					return err
				}
				continue
			}
			if isHeadersKey(keyName) && value.Kind == yaml.MappingNode {
				for j := 0; j+1 < len(value.Content); j += 2 {
					header := value.Content[j]
					if err := visit(joinPath(childPath, header.Value), value.Content[j+1]); err != nil {
						return err
					}
				}
				continue
			}
			if err := walkCredentials(value, childPath, visit); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, item := range node.Content {
			if err := walkCredentials(item, fmt.Sprintf("%s[%d]", path, i), visit); err != nil {
				return err
			}
		}
	case yaml.AliasNode:
		return fmt.Errorf("%w: YAML aliases are not supported in credential-bearing documents", ErrInvalid)
	}
	return nil
}

func joinPath(base, key string) string {
	if base == "" {
		return key
	}
	return base + "." + key
}

// inspectConfig rejects credential material anywhere in config.yml: that file is
// projected from a ConfigMap and backed by ordinary storage.
func inspectConfig(raw string) error {
	doc, err := parseDocument(raw)
	if err != nil {
		return err
	}
	return walkCredentials(doc.Content[0], "", func(path string, value *yaml.Node) error {
		return fmt.Errorf("%w at %s", ErrPlatformCredential, path)
	})
}

// ValidateConfigYAML validates an editable config.yml document.
func ValidateConfigYAML(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("%w: config.yml is empty", ErrInvalid)
	}
	return inspectConfig(raw)
}

// MergeModelsYAML applies redaction to incoming editor content. Non-sentinel
// credential values become new secrets; the sentinel preserves the stored value
// at the same path; an empty value explicitly clears it. The returned masked text
// keeps unknown fields, ordering and comments.
func MergeModelsYAML(incoming string, stored map[string]string) (string, map[string]string, error) {
	if strings.TrimSpace(incoming) == "" {
		return "", nil, fmt.Errorf("%w: models.yml is empty", ErrInvalid)
	}
	doc, err := parseDocument(incoming)
	if err != nil {
		return "", nil, err
	}
	if _, err := providersFromDocument(doc.Content[0]); err != nil {
		return "", nil, err
	}
	values := make(map[string]string)
	err = walkCredentials(doc.Content[0], "", func(path string, value *yaml.Node) error {
		if value.Kind != yaml.ScalarNode {
			return fmt.Errorf("%w: credential at %s must be a scalar", ErrInvalid, path)
		}
		switch value.Value {
		case RedactionSentinel:
			kept, ok := stored[path]
			if !ok {
				return fmt.Errorf("%w at %s", ErrUnknownSentinel, path)
			}
			values[path] = kept
			value.Tag = "!!str"
			value.Style = 0
		case "":
			// Empty headers remain valid strings; native provider apiKey is omitted below.
			value.Tag = "!!str"
		default:
			values[path] = value.Value
			value.Value = RedactionSentinel
			value.Tag = "!!str"
			value.Style = 0
		}
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	omitEmptyProviderAPIKeys(doc)
	masked, err := marshalDocument(doc)
	if err != nil {
		return "", nil, err
	}
	return masked, values, nil
}

// RenderModelsYAML replaces sentinels in stored masked content with exact
// credential values. Every sentinel must have a value; a missing value means the
// active Secret is incomplete and the operation fails closed.
func RenderModelsYAML(masked string, values map[string]string) (string, error) {
	if strings.TrimSpace(masked) == "" {
		return "", fmt.Errorf("%w: masked models.yml is empty", ErrInvalid)
	}
	doc, err := parseDocument(masked)
	if err != nil {
		return "", err
	}
	if _, err := providersFromDocument(doc.Content[0]); err != nil {
		return "", err
	}
	err = walkCredentials(doc.Content[0], "", func(path string, value *yaml.Node) error {
		if value.Kind != yaml.ScalarNode {
			return fmt.Errorf("%w: credential at %s must be a scalar", ErrInvalid, path)
		}
		if value.Value != RedactionSentinel {
			return nil
		}
		exact, ok := values[path]
		if !ok {
			return fmt.Errorf("%w: no stored value at %s", ErrCredentialsUnavailable, path)
		}
		value.Value = exact
		value.Tag = "!!str"
		value.Style = 0
		return nil
	})
	if err != nil {
		return "", err
	}
	omitEmptyProviderAPIKeys(doc)
	return marshalDocument(doc)
}

// OMP 18.12.6 rejects empty apiKey; clearing omits it without changing auth.
// Only this native field is omitted: empty headers and unknown fields survive.
func omitEmptyProviderAPIKeys(doc *yaml.Node) {
	root := doc.Content[0]
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "providers" {
			continue
		}
		providers := root.Content[i+1]
		for j := 1; j < len(providers.Content); j += 2 {
			provider := providers.Content[j]
			for k := 0; k+1 < len(provider.Content); k += 2 {
				key, value := provider.Content[k], provider.Content[k+1]
				if key.Value != "apiKey" || value.Kind != yaml.ScalarNode || value.Value != "" {
					continue
				}
				comments := strings.TrimSpace(strings.Join([]string{key.HeadComment, key.LineComment, value.HeadComment, value.LineComment, key.FootComment, value.FootComment}, "\n"))
				provider.Content = append(provider.Content[:k], provider.Content[k+2:]...)
				if comments != "" {
					if k < len(provider.Content) {
						provider.Content[k].HeadComment = comments + "\n" + provider.Content[k].HeadComment
					} else {
						provider.FootComment = comments + "\n" + provider.FootComment
					}
				}
				break
			}
		}
	}
}

func marshalDocument(doc *yaml.Node) (string, error) {
	var out strings.Builder
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return "", fmt.Errorf("%w: encode YAML: %v", ErrInvalid, err)
	}
	if err := enc.Close(); err != nil {
		return "", fmt.Errorf("%w: close YAML encoder: %v", ErrInvalid, err)
	}
	return out.String(), nil
}
