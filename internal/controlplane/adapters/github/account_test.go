package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

type accountTransport struct {
	endpoint  string
	transport http.RoundTripper
}

func (l accountTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	u := *r.URL
	clone.URL = &u
	clone.URL.Scheme, clone.URL.Host = "https", strings.TrimPrefix(l.endpoint, "https://")
	return l.transport.RoundTrip(clone)
}

func TestAccountCheckRequiresActualOAuthScopesAndPreservesGrantedSet(t *testing.T) {
	for _, tc := range []struct {
		scopes string
		valid  bool
	}{
		{"repo, read:org, gist", true},
		{"repo, admin:org, gist, workflow", true},
		{"read:org, gist", false},
		{"repo, read:org", false},
		{"", false},
	} {
		t.Run(tc.scopes, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/user" || r.Header.Get("Authorization") != "Bearer synthetic-oauth" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("X-OAuth-Scopes", tc.scopes)
				_, _ = w.Write([]byte(`{"id":123,"login":"fixture"}`))
			}))
			defer server.Close()
			checker := NewAccountChecker()
			checker.Client.Transport = accountTransport{server.URL, server.Client().Transport}
			account, err := checker.CheckAccount(context.Background(), "synthetic-oauth")
			if !tc.valid {
				if !errors.Is(err, apperr.ErrInvalid) {
					t.Fatal("missing OAuth scopes admitted", err)
				}
				return
			}
			if err != nil || account.ID != 123 || !slices.Equal(account.Scopes, strings.Split(tc.scopes, ", ")) {
				t.Fatal("actual granted scopes or account lost", account, err)
			}
		})
	}
}
