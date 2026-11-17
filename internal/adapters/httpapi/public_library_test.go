package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane"
)

func TestPublicHTTPAuthenticatedReleaseAndManagementCopyOwnership(t *testing.T) {
	s := newTestServer(t, "test-token")
	store := fixtureStore(s)
	s.SetPublicLibrary(store)
	ctx := context.Background()
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := s.accounts.Create(ctx, admin.ID, "public-author")
	if err != nil {
		t.Fatal(err)
	}
	password := rand.Text()
	if err = s.accounts.ChangePassword(ctx, issued.User.ID, issued.TemporaryPassword, password); err != nil {
		t.Fatal(err)
	}
	authorCookie := loginNamed(t, s, issued.User.Username, password)
	adminCookie := loginSession(t, s.Handler(), "")
	authorCtx := accounts.WithAccess(ctx, accounts.Access{ActorID: issued.User.ID, OwnerID: issued.User.ID})
	source, err := store.SaveInstruction(authorCtx, instructions.Instruction{ID: "author-instruction", Name: "Shared", Agent: "codex", Content: "fixed original"})
	if err != nil {
		t.Fatal(err)
	}
	if rec := serveSession(s, "GET", "/v1/public-resources", nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous public library: %d %s", rec.Code, rec.Body.String())
	}
	published := accountRequestTest(s, "POST", "/v1/public-resources", authorCookie, controlplane.PublishResource{Kind: "instruction", SourceID: source.ID, Revision: source.Revision})
	if published.Code != http.StatusCreated {
		t.Fatalf("publish: %d %s", published.Code, published.Body.String())
	}
	var v controlplane.PublicVersion
	if err = json.Unmarshal(published.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if rec := serveSession(s, "GET", "/v1/public-resources/"+v.ID, adminCookie, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "fixed original") {
		t.Fatalf("authenticated public read: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveSession(s, "GET", "/v1/instructions/"+source.ID, adminCookie, ""); rec.Code != http.StatusNotFound {
		t.Fatal("public release opened private author source")
	}
	req := httptest.NewRequest("POST", "/v1/public-resources/"+v.ID+"/copy", strings.NewReader(`{"name":"My independent copy"}`))
	req.AddCookie(adminCookie)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("X-AP-Context", "management")
	copied := httptest.NewRecorder()
	s.Handler().ServeHTTP(copied, req)
	if copied.Code != http.StatusCreated {
		t.Fatalf("management copy: %d %s", copied.Code, copied.Body.String())
	}
	var copy struct {
		ID string `json:"id"`
	}
	if err = json.Unmarshal(copied.Body.Bytes(), &copy); err != nil {
		t.Fatal(err)
	}
	if rec := serveSession(s, "GET", "/v1/instructions/"+copy.ID, adminCookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("copy did not belong to actor personal view: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveSession(s, "GET", "/v1/instructions/"+copy.ID, authorCookie, ""); rec.Code != http.StatusNotFound {
		t.Fatal("copy belonged to original author")
	}
	if rec := accountRequestTest(s, "POST", "/v1/public-resources/"+v.ID+"/withdraw", authorCookie, map[string]bool{"all": false}); rec.Code != http.StatusNoContent {
		t.Fatalf("withdraw: %d %s", rec.Code, rec.Body.String())
	}
	if rec := accountRequestTest(s, "POST", "/v1/public-resources/"+v.ID+"/copy", adminCookie, map[string]string{"name": "Rejected"}); rec.Code != http.StatusConflict {
		t.Fatalf("withdrawn version copied: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveSession(s, "GET", "/v1/instructions/"+copy.ID, adminCookie, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "fixed original") {
		t.Fatal("withdrawal revoked or changed independent copy")
	}
}
