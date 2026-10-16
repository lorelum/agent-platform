package codex

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestDecodeCatalogActivation(t *testing.T) {
	sha := "expected-hash"
	good := json.RawMessage(`{"restarted":true,"catalogSHA256":"expected-hash","verification":"paseo-model-list"}`)
	if restarted, err := decodeCatalogActivation(good, sha); err != nil || !restarted {
		t.Fatalf("confirmed result: %v %v", restarted, err)
	}
	for _, raw := range []string{`{bad`, `{}`, `{"restarted":true}`, `{"restarted":false}`, `{"restarted":true,"catalogSHA256":"wrong","verification":"paseo-model-list"}`} {
		if _, err := decodeCatalogActivation(json.RawMessage(raw), sha); err == nil {
			t.Fatalf("old/malformed/unconfirmed result accepted: %s", raw)
		}
	}
}

type fakeCaller struct {
	method string
	params any
	raw    json.RawMessage
	err    error
}

func (f *fakeCaller) Call(_ context.Context, _ string, method string, params any) (json.RawMessage, error) {
	f.method, f.params = method, params
	return f.raw, f.err
}

func TestCatalogReloaderFailsClosed(t *testing.T) {
	ok := &fakeCaller{raw: json.RawMessage(`{"restarted":true,"catalogSHA256":"h","verification":"paseo-model-list"}`)}
	if restarted, err := NewCatalogReloader(ok).ReloadCatalog(context.Background(), "ctr", "h"); err != nil || !restarted {
		t.Fatalf("confirmed activation: %v %v", restarted, err)
	}
	if ok.method != "agent/apply-codex-catalog" || ok.params.(map[string]any)["catalogSHA256"] != "h" {
		t.Fatalf("call = %q %v", ok.method, ok.params)
	}
	transport := errors.New("no handle")
	if _, err := NewCatalogReloader(&fakeCaller{err: transport}).ReloadCatalog(context.Background(), "ctr", "h"); !errors.Is(err, transport) {
		t.Fatalf("transport error must surface: %v", err)
	}
	old := &fakeCaller{raw: json.RawMessage(`{"restarted":true}`)}
	if restarted, err := NewCatalogReloader(old).ReloadCatalog(context.Background(), "ctr", "h"); err == nil || restarted {
		t.Fatalf("old worker response accepted: %v %v", restarted, err)
	}
}
