package k8s_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
)

// Real client-go HTTP, since the official fake intentionally has no transport
// retries/redirects. A write can commit even when its acknowledgement is lost.
func TestGitHubSecretSaveNeverReplaysOrFollowsRedirect(t *testing.T) {
	for _, create := range []bool{false, true} {
		for _, status := range []int{http.StatusServiceUnavailable, http.StatusTemporaryRedirect} {
			t.Run(map[bool]string{false: "update", true: "create"}[create]+"/"+http.StatusText(status), func(t *testing.T) {
				id := "github-000000000001"
				secret := &corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{Name: id + "-oauth", Namespace: "agents", ResourceVersion: "1", Labels: map[string]string{k8s.LabelManagedBy: k8s.ManagedByValue, "agentplatform.io/github-config": id}}, Data: map[string][]byte{"token": []byte("synthetic-old")}}
				var mu sync.Mutex
				writes, redirects := 0, 0
				committed := ""
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					if r.URL.Path == "/unexpected" {
						redirects++
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					if r.Method == http.MethodGet {
						if create {
							w.WriteHeader(http.StatusNotFound)
							_ = json.NewEncoder(w).Encode(metav1.Status{Status: "Failure", Reason: metav1.StatusReasonNotFound, Code: 404})
							return
						}
						_ = json.NewEncoder(w).Encode(secret)
						return
					}
					writes++
					body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
					var submitted corev1.Secret
					if err != nil {
						t.Error(err)
						w.WriteHeader(400)
						return
					}
					if _, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, &submitted); err != nil {
						t.Error(err)
						w.WriteHeader(400)
						return
					}
					if submitted.Name != secret.Name || (!create && submitted.ResourceVersion != "1") {
						t.Error("credential save lost identity/resourceVersion")
						w.WriteHeader(400)
						return
					}
					if status == http.StatusTemporaryRedirect {
						w.Header().Set("Location", "/unexpected")
						w.WriteHeader(status)
						return
					}
					committed = string(submitted.Data["token"])
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(metav1.Status{Status: "Failure", Reason: metav1.StatusReasonServiceUnavailable, Code: int32(status)})
				}))
				defer server.Close()
				client, err := k8s.NewClient(server.URL, k8s.ClientAuth{BearerToken: "synthetic-kubernetes"}, "", "agents")
				if err != nil {
					t.Fatal(err)
				}
				secrets := k8s.NewGitHubSecrets(client)
				err = secrets.WriteGitHubToken(context.Background(), id, []byte("synthetic-new"))
				if !errors.Is(err, connections.ErrSaveUnknown) {
					t.Fatal("dispatched write falsely settled", err)
				}
				mu.Lock()
				defer mu.Unlock()
				if writes != 1 || redirects != 0 {
					t.Fatalf("credential save replayed/followed redirect: writes=%d redirects=%d", writes, redirects)
				}
				if status == http.StatusServiceUnavailable && committed != "synthetic-new" {
					t.Fatal("fixture did not exercise committed-but-unconfirmed save")
				}
			})
		}
	}
}
