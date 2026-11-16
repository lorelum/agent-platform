package secretpolicy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
)

const MaxJSONBytes = 64 << 10

var sensitiveJSONKeys = map[string]struct{}{
	"api_key": {}, "apikey": {}, "secret": {}, "token": {},
	"password": {}, "authorization": {}, "base_url": {}, "bearer": {},
	"credential": {}, "credentials": {}, "key": {}, "private_key": {},
	"client_secret": {}, "access_token": {}, "refresh_token": {},
	"secret_key": {}, "api_secret": {},
}

var sensitiveURLQueryKeys = map[string]struct{}{
	"key": {}, "api_key": {}, "apikey": {}, "secret": {}, "token": {},
	"password": {}, "authorization": {}, "bearer": {},
	"credential": {}, "credentials": {}, "access_token": {},
	"refresh_token": {}, "client_secret": {},
}

var credentialValuePrefixes = []string{
	"sk-", "sk_", "ghp_", "github_pat_", "glpat-", "xoxb-", "xoxp-",
	"xoxa-", "xoxr-", "aiza", "akia", "asia", "hf_", "npm_", "pypi-",
}

func EnsureJSONEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("storage: JSON contains multiple values")
		}
		return fmt.Errorf("storage: invalid trailing JSON: %w", err)
	}
	return nil
}

// validateJSONContent 校验 JSON 语法、大小和 Secret 防线。键名仍只做完整匹配，
// 不做子串或下划线分词匹配；值级检查只拦截可识别的凭据载荷。
func ValidateJSONContent(raw []byte) error {
	return ValidateJSONContentLimit(raw, MaxJSONBytes)
}

// ValidateJSONContentLimit keeps the same credential checks for documents with
// a different size boundary, such as an already-rendered ConfigMap catalog.
func ValidateJSONContentLimit(raw []byte, maxBytes int) error {
	if len(raw) == 0 {
		return nil
	}
	if len(raw) > maxBytes {
		return fmt.Errorf("storage: JSON exceeds %d bytes", maxBytes)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return fmt.Errorf("storage: invalid JSON: %w", err)
	}
	if err := EnsureJSONEOF(dec); err != nil {
		return err
	}
	return validateJSONValue(value, "$")
}

func normalizeJSONKey(key string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(key), "-", "_"))
}

func validateJSONValue(value any, path string) error {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if _, forbidden := sensitiveJSONKeys[normalizeJSONKey(key)]; forbidden {
				return fmt.Errorf("storage: sensitive JSON key %q at %s", key, path)
			}
			if err := validateJSONValue(child, path+"."+key); err != nil {
				return err
			}
		}
	case string:
		if err := validateCredentialValue(v, path); err != nil {
			return err
		}
	case []any:
		for i, child := range v {
			if err := validateJSONValue(child, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateCredentialValue(value, path string) error {
	trimmed := strings.TrimSpace(value)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "bearer ") || strings.HasPrefix(lower, "basic ") {
		return fmt.Errorf("storage: credential-like JSON value at %s", path)
	}
	for _, prefix := range credentialValuePrefixes {
		if strings.HasPrefix(lower, prefix) {
			return fmt.Errorf("storage: credential-like JSON value at %s", path)
		}
	}
	u, err := url.Parse(trimmed)
	if err == nil && u.IsAbs() {
		for key := range u.Query() {
			if _, forbidden := sensitiveURLQueryKeys[normalizeJSONKey(key)]; forbidden {
				return fmt.Errorf("storage: credential-like URL query key %q at %s", key, path)
			}
		}
	}
	return nil
}
