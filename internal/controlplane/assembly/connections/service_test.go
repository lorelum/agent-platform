package connections_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	githubadapter "github.com/lorelum/agent-platform/internal/controlplane/adapters/github"
	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest"
	storage "github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	. "github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

type localTransport struct {
	endpoint  string
	transport http.RoundTripper
}

func (l localTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	u := *r.URL
	clone.URL = &u
	clone.URL.Scheme, clone.URL.Host = "https", strings.TrimPrefix(l.endpoint, "https://")
	return l.transport.RoundTrip(clone)
}

type loginResult struct {
	token string
	err   error
}
type loginCall struct {
	result    chan loginResult
	cancelled <-chan struct{}
}
type controlledLogin struct {
	calls chan loginCall
	stop  chan struct{}
}

func (l *controlledLogin) Login(ctx context.Context, publish func(DeviceCode)) (string, error) {
	call := loginCall{result: make(chan loginResult, 1), cancelled: ctx.Done()}
	l.calls <- call
	publish(DeviceCode{UserCode: "ABCD-1234", VerificationURI: "https://github.com/login/device"})
	// Deliberately allow a late success: the domain must reject it independently
	// of the native process cancellation tested in adapters/github.
	select {
	case result := <-call.result:
		return result.token, result.err
	case <-l.stop:
		return "", context.Canceled
	}
}

type authorizationFixture struct {
	service *Service
	store   *storage.Store
	dbPath  string
	secrets *k8s.GitHubSecrets
	cluster k8stest.GitHubFixture
	checker *githubadapter.AccountChecker
	login   *controlledLogin
}

func newAuthorizationFixture(t *testing.T, ctx context.Context) authorizationFixture {
	t.Helper()
	store, dbPath := sqlitetest.New(t)
	cluster := k8stest.NewGitHubFixture(t)
	secrets := cluster.Secrets
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-OAuth-Scopes", "gist, read:org, repo")
		switch r.Header.Get("Authorization") {
		case "Bearer synthetic-first", "Bearer synthetic-next":
			_, _ = w.Write([]byte(`{"id":123,"login":"renamed-account"}`))
		case "Bearer synthetic-other":
			_, _ = w.Write([]byte(`{"id":456,"login":"other-account"}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(server.Close)
	checker := githubadapter.NewAccountChecker()
	checker.Client.Transport = localTransport{server.URL, server.Client().Transport}
	login := &controlledLogin{calls: make(chan loginCall, 8), stop: make(chan struct{})}
	service := New(store, secrets, checker)
	if err := service.EnableAuthorization(ctx, login); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(login.stop); service.Close() })
	return authorizationFixture{service, store, dbPath, secrets, cluster, checker, login}
}
func waitState(t *testing.T, service *Service, id, state string) Authorization {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		a, err := service.Authorization(id)
		if err != nil {
			t.Fatal(err)
		}
		if a.State == state {
			return a
		}
		select {
		case <-deadline:
			t.Fatalf("state=%s, want %s", a.State, state)
		case <-time.After(time.Millisecond):
		}
	}
}
func start(t *testing.T, f authorizationFixture, id, name, config string) (Authorization, loginCall) {
	t.Helper()
	a, err := f.service.StartAuthorization(context.Background(), id, name, config)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case call := <-f.login.calls:
		return a, call
	case <-time.After(5 * time.Second):
		t.Fatal("login was not started")
	}
	return Authorization{}, loginCall{}
}
func seedAuthorized(t *testing.T, f authorizationFixture) GitHubConfig {
	t.Helper()
	c := GitHubConfig{ID: "github-000000000001", Name: "shared", AccountID: 123, Login: "old-login", SecretName: "github-000000000001-oauth"}
	if err := f.store.CreateGitHubConfig(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if err := f.secrets.WriteGitHubToken(context.Background(), c.ID, []byte("synthetic-first")); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCheckPersistsRenamedAccount(t *testing.T) {
	f := newAuthorizationFixture(t, context.Background())
	c := seedAuthorized(t, f)
	view, err := f.service.Check(context.Background(), c.ID)
	if err != nil || view.Login != "renamed-account" || view.AccountID != c.AccountID || !view.CredentialAvailable {
		t.Fatal("account check did not return the verified identity", view, err)
	}
	stored, err := f.store.GetGitHubConfig(context.Background(), c.ID)
	if err != nil || stored.Login != view.Login || stored.AccountID != c.AccountID {
		t.Fatal("account check did not persist the rename", stored, err)
	}
}

type singleReadSecrets struct {
	Secrets
	read bool
}

func (s *singleReadSecrets) ReadGitHubToken(ctx context.Context, id string) ([]byte, error) {
	if s.read {
		return nil, ErrUnavailable
	}
	s.read = true
	return s.Secrets.ReadGitHubToken(ctx, id)
}

func TestVerifiedCheckSurvivesSubsequentSecretReadOutage(t *testing.T) {
	f := newAuthorizationFixture(t, context.Background())
	c := seedAuthorized(t, f)
	service := New(f.store, &singleReadSecrets{Secrets: f.secrets}, f.checker)
	view, err := service.Check(context.Background(), c.ID)
	if err != nil || view.AccountID != c.AccountID || !view.CredentialAvailable {
		t.Fatal("verified account check reread the credential", view, err)
	}
	if _, err := service.List(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatal("list did not report the credential outage", err)
	}
}

func TestUnchangedAccountCheckDoesNotNeedDatabaseWriter(t *testing.T) {
	f := newAuthorizationFixture(t, context.Background())
	c := seedAuthorized(t, f)
	if err := f.store.UpdateGitHubAccount(context.Background(), c.ID, Account{ID: c.AccountID, Login: "renamed-account"}); err != nil {
		t.Fatal(err)
	}
	writer, err := sql.Open("sqlite", f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	conn, err := writer.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	view, err := f.service.Check(ctx, c.ID)
	if err != nil || view.Login != "renamed-account" || view.AccountID != c.AccountID || !view.CredentialAvailable {
		t.Fatal("unchanged account check required a database writer", view, err)
	}
}

func TestLostNewAuthorizationResponseResumesSameAttempt(t *testing.T) {
	f := newAuthorizationFixture(t, context.Background())
	id := "00000000-0000-0000-0000-000000000001"
	first, call := start(t, f, id, "pending", "")
	replayed, err := f.service.StartAuthorization(context.Background(), id, "pending", "")
	if err != nil || replayed.ConfigID != first.ConfigID {
		t.Fatal("retry created another configuration or login", err)
	}
	if _, err := f.service.StartAuthorization(context.Background(), id, "another-name", ""); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("same attempt id accepted different input", err)
	}
	call.result <- loginResult{err: errors.New("declined")}
	waitState(t, f.service, id, "failed")
	pending, err := f.store.GetGitHubConfig(context.Background(), first.ConfigID)
	if err != nil || pending.AccountID != 0 || pending.Name != "pending" {
		t.Fatal("failed new authorization claimed an account", pending, err)
	}
}

func TestAuthorizationRejectsIdentityAndFailuresWithoutChangingCredential(t *testing.T) {
	for _, result := range []loginResult{{token: "synthetic-other"}, {token: "invalid"}, {err: errors.New("sensitive native failure")}} {
		t.Run(result.token, func(t *testing.T) {
			f := newAuthorizationFixture(t, context.Background())
			c := seedAuthorized(t, f)
			id := "00000000-0000-0000-0000-000000000001"
			_, call := start(t, f, id, "", c.ID)
			call.result <- result
			a := waitState(t, f.service, id, "failed")
			if a.UserCode != "" || a.VerificationURI != "" {
				t.Fatal("finished authorization retained a browser challenge")
			}
			stored, err := f.secrets.ReadGitHubToken(context.Background(), c.ID)
			if err != nil || string(stored) != "synthetic-first" {
				t.Fatal("failure changed original credential", err)
			}
			encoded, _ := json.Marshal(a)
			if strings.Contains(string(encoded), "sensitive") || strings.Contains(string(encoded), "synthetic") {
				t.Fatal("native output/credential leaked")
			}
		})
	}
}

func TestCancellationWaitsForCleanupBeforeNextAuthorization(t *testing.T) {
	f := newAuthorizationFixture(t, context.Background())
	c := seedAuthorized(t, f)
	old := "00000000-0000-0000-0000-000000000001"
	_, late := start(t, f, old, "", c.ID)
	cancelled := make(chan Authorization, 2)
	go func() { a, _ := f.service.CancelAuthorization(old); cancelled <- a }()
	<-late.cancelled
	progress, err := f.service.Authorization(old)
	if err != nil || progress.State == "cancelled" {
		t.Fatal("cancellation completed before login cleanup", progress, err)
	}
	go func() { a, _ := f.service.CancelAuthorization(old); cancelled <- a }()
	if token, err := f.secrets.ReadGitHubToken(context.Background(), c.ID); err != nil || string(token) != "synthetic-first" {
		t.Fatal("cancellation changed old credential")
	}
	newID := "00000000-0000-0000-0000-000000000002"
	if _, err := f.service.StartAuthorization(context.Background(), newID, "", c.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("new authorization started before previous cleanup", err)
	}
	late.result <- loginResult{token: "synthetic-next"}
	for range 2 {
		select {
		case a := <-cancelled:
			if a.State != "cancelled" {
				t.Fatal(a.State)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cancellation did not finish")
		}
	}
	if token, err := f.secrets.ReadGitHubToken(context.Background(), c.ID); err != nil || string(token) != "synthetic-first" {
		t.Fatal("cancelled late result changed the credential", err)
	}
	_, next := start(t, f, newID, "", c.ID)
	next.result <- loginResult{token: "synthetic-next"}
	waitState(t, f.service, newID, "succeeded")
	if token, err := f.secrets.ReadGitHubToken(context.Background(), c.ID); err != nil || string(token) != "synthetic-next" {
		t.Fatal("late result overwrote later success")
	}
	metadata, err := f.store.GetGitHubConfig(context.Background(), c.ID)
	if err != nil || metadata.AccountID != 123 || metadata.Login != "renamed-account" {
		t.Fatal("stable identity or renamed login lost", err)
	}
}

func TestCancelledNewAuthorizationCannotPersistLateCredential(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newAuthorizationFixture(t, ctx)
	id := "00000000-0000-0000-0000-000000000001"
	a, call := start(t, f, id, "new-config", "")
	cancel()
	call.result <- loginResult{token: "synthetic-first"}
	waitState(t, f.service, id, "cancelled")
	items, err := f.service.List(context.Background())
	if err != nil || len(items) != 1 || items[0].CredentialAvailable {
		t.Fatal("unfinished new login advertised authorized", err)
	}
	if _, err := f.service.Resolve(context.Background(), a.ConfigID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("unfinished config admitted", err)
	}
}

func TestDeadlineRejectsLateSuccessfulLogin(t *testing.T) {
	f := newAuthorizationFixture(t, context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.service.EnableAuthorization(ctx, f.login); err != nil {
		t.Fatal(err)
	}
	id := "00000000-0000-0000-0000-000000000001"
	a, call := start(t, f, id, "expires", "")
	<-ctx.Done()
	call.result <- loginResult{token: "synthetic-first"}
	waitState(t, f.service, id, "expired")
	if token, err := f.secrets.ReadGitHubToken(context.Background(), a.ConfigID); err != nil || len(token) != 0 {
		t.Fatal("expired attempt saved a credential", err)
	}
}

func TestDispatchedSaveCannotBeSafelyCancelledOrReplayed(t *testing.T) {
	f := newAuthorizationFixture(t, context.Background())
	c := seedAuthorized(t, f)
	entered, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	f.cluster.LoseUpdateResponse(entered, release)
	id := "00000000-0000-0000-0000-000000000001"
	_, call := start(t, f, id, "", c.ID)
	call.result <- loginResult{token: "synthetic-next"}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("save was not dispatched")
	}
	a, err := f.service.CancelAuthorization(id)
	if err != nil || a.State != "saving" {
		t.Fatal("dispatched save advertised cancelled", a, err)
	}
	if _, err := f.service.StartAuthorization(context.Background(), "00000000-0000-0000-0000-000000000002", "", c.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("concurrent save admitted", err)
	}
	close(release)
	waitState(t, f.service, id, "unconfirmed")
	if token, err := f.secrets.ReadGitHubToken(context.Background(), c.ID); err != nil || string(token) != "synthetic-next" {
		t.Fatal("fixture did not commit the unknown write")
	}
	writes := f.cluster.Writes()
	replay, err := f.service.StartAuthorization(context.Background(), id, "", c.ID)
	if err != nil || replay.State != "unconfirmed" {
		t.Fatal("unknown write replayed", err)
	}
	if f.cluster.Writes() != writes {
		t.Fatal("replay wrote credentials")
	}
	if err := f.service.Delete(context.Background(), c.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("unknown save deleted", err)
	}
}

func TestRejectedSecretSaveIsFailureNotSuccess(t *testing.T) {
	f := newAuthorizationFixture(t, context.Background())
	c := seedAuthorized(t, f)
	f.cluster.RejectUpdates()
	id := "00000000-0000-0000-0000-000000000001"
	_, call := start(t, f, id, "", c.ID)
	call.result <- loginResult{token: "synthetic-next"}
	waitState(t, f.service, id, "failed")
	token, err := f.secrets.ReadGitHubToken(context.Background(), c.ID)
	if err != nil || string(token) != "synthetic-first" {
		t.Fatal("rejected save changed old credential", err)
	}
}
