package sandbox_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

const (
	testTemplateImage = "registry.example.internal/sandbox/ubuntu-node@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	testDaemonImage   = "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{now: t.UTC()} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type fakeRuntime struct {
	mu sync.Mutex

	secrets             map[string]sandbox.ObservedSecret
	secretGatewayTokens map[string]string
	pods                map[string]sandbox.ObservedPod

	secretCreates int
	podCreates    int
	secretDeletes int
	podDeletes    int
	stopCalls     []string
	idleFences    int
	uidSeq        atomic.Int64

	// Hooks for deterministic blocking, failure injection, or custom responses.
	onCreateSecret           func(ctx context.Context, sandboxID, creationID string, deadlineAt time.Time, gatewayToken string) (sandbox.CreateResult, bool)
	onReadSecretGatewayToken func(ctx context.Context, sandboxID, expectedSecretUID, expectedCreationID, expectedTokenSHA256 string) (string, error, bool)
	onCreatePod              func(ctx context.Context, spec sandbox.PodSpec) (sandbox.CreateResult, bool)
	onGetPod                 func(ctx context.Context, sandboxID string, forCleanup bool) (sandbox.ObservedPod, error, bool)
	onGetSecret              func(ctx context.Context, sandboxID string, forCleanup bool) (sandbox.ObservedSecret, error, bool)
	onDeletePod              func(ctx context.Context, sandboxID, expectedUID string) (sandbox.DeleteResult, bool)
	onDeleteSecret           func(ctx context.Context, sandboxID, expectedUID string) (sandbox.DeleteResult, bool)
	onVerifyReady            func(ctx context.Context, exp sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error, bool)
	onDaemonStatus           func(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.StatusResponse, error, bool)
	onIdleFence              func(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.IdleFenceResponse, error, bool)
	onStopDaemon             func(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.StopRequest) (daemonv1.StopResponse, error, bool)
	onStreamUpload           func(ctx context.Context, req sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool)
	onGetUpload              func(ctx context.Context, sandboxID, expectedPodUID, uploadKey string, useCleanupBudget bool) (daemonv1.UploadState, error, bool)
	onFenceUploadAbsent      func(ctx context.Context, sandboxID, expectedPodUID, uploadKey string, useCleanupBudget bool) (daemonv1.UploadFenceAbsentResponse, error, bool)
	onStreamExport           func(ctx context.Context, sandboxID, expectedPodUID string, req []byte, maxDuration, idleTimeout time.Duration) (*sandbox.ExportStream, error, bool)
	onSubmitExec             func(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.ExecRequest, gwCreds *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool)
	onListExecs              func(ctx context.Context, sandboxID, expectedPodUID string, useCleanupBudget bool) ([]daemonv1.ExecState, error, bool)
	onGetExec                func(ctx context.Context, sandboxID, expectedPodUID, execID string, waitMs int, useCleanupBudget bool) (daemonv1.ExecState, error, bool)
	onFenceExecAbsent        func(ctx context.Context, sandboxID, expectedPodUID, execID string, useCleanupBudget bool) (daemonv1.ExecFenceAbsentResponse, error, bool)
	onKillExec               func(ctx context.Context, sandboxID, expectedPodUID, execID string, graceSec int) (daemonv1.ExecState, int, error, bool)
	onReadExecLogs           func(ctx context.Context, sandboxID, expectedPodUID, execID, stream string, offset, maxBytes int64) (sandbox.ExecLogSlice, error, bool)

	clock *fakeClock
}

func newFakeRuntime(clock *fakeClock) *fakeRuntime {
	return &fakeRuntime{
		secrets:             make(map[string]sandbox.ObservedSecret),
		secretGatewayTokens: make(map[string]string),
		pods:                make(map[string]sandbox.ObservedPod),
		clock:               clock,
	}
}

func (f *fakeRuntime) CreateSecret(ctx context.Context, sandboxID, creationID string, deadlineAt time.Time, gatewayToken string) sandbox.CreateResult {
	f.mu.Lock()
	hook := f.onCreateSecret
	f.mu.Unlock()
	if hook != nil {
		if res, handled := hook(ctx, sandboxID, creationID, deadlineAt, gatewayToken); handled {
			return res
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secretCreates++
	name := "sbx-" + sandboxID + "-tls"
	if _, exists := f.secrets[sandboxID]; exists {
		return sandbox.CreateResult{Name: name, Outcome: sandbox.OpAlreadyExists, Err: errors.New("already exists")}
	}
	uid := fmt.Sprintf("sec-uid-%d", f.uidSeq.Add(1))
	f.secrets[sandboxID] = sandbox.ObservedSecret{
		Exists:     true,
		Name:       name,
		UID:        uid,
		Owned:      true,
		CreationID: creationID,
	}
	if gatewayToken != "" {
		f.secretGatewayTokens[sandboxID] = gatewayToken
	}
	return sandbox.CreateResult{Name: name, UID: uid, Outcome: sandbox.OpSucceeded}
}

func (f *fakeRuntime) ReadSecretGatewayToken(ctx context.Context, sandboxID, expectedSecretUID, expectedCreationID, expectedTokenSHA256 string) (string, error) {
	f.mu.Lock()
	hook := f.onReadSecretGatewayToken
	f.mu.Unlock()
	if hook != nil {
		if tok, err, handled := hook(ctx, sandboxID, expectedSecretUID, expectedCreationID, expectedTokenSHA256); handled {
			return tok, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	sec, ok := f.secrets[sandboxID]
	if !ok || !sec.Exists || !sec.Owned || sec.UID != expectedSecretUID || sec.CreationID != expectedCreationID {
		return "", sandbox.ErrRuntimeSecretInvalid
	}
	tok, ok := f.secretGatewayTokens[sandboxID]
	if !ok || tok == "" {
		return "", sandbox.ErrRuntimeSecretInvalid
	}
	sum := sha256.Sum256([]byte(tok))
	if hex.EncodeToString(sum[:]) != expectedTokenSHA256 {
		return "", sandbox.ErrRuntimeSecretInvalid
	}
	return tok, nil
}

func (f *fakeRuntime) CreatePod(ctx context.Context, spec sandbox.PodSpec) sandbox.CreateResult {
	f.mu.Lock()
	hook := f.onCreatePod
	f.mu.Unlock()
	if hook != nil {
		if res, handled := hook(ctx, spec); handled {
			return res
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.podCreates++
	name := "sbx-" + spec.SandboxID
	if _, exists := f.pods[spec.SandboxID]; exists {
		return sandbox.CreateResult{Name: name, Outcome: sandbox.OpAlreadyExists, Err: errors.New("already exists")}
	}
	uid := fmt.Sprintf("pod-uid-%d", f.uidSeq.Add(1))
	f.pods[spec.SandboxID] = sandbox.ObservedPod{
		Exists:     true,
		Name:       name,
		UID:        uid,
		IP:         "10.244.0.10",
		Phase:      sandbox.PodPhaseRunning,
		Owned:      true,
		CreationID: spec.CreationID,
	}
	return sandbox.CreateResult{Name: name, UID: uid, Outcome: sandbox.OpSucceeded}
}

func (f *fakeRuntime) GetSecret(ctx context.Context, sandboxID string) (sandbox.ObservedSecret, error) {
	return f.getSecret(ctx, sandboxID, false)
}

func (f *fakeRuntime) GetSecretForCleanup(ctx context.Context, sandboxID string) (sandbox.ObservedSecret, error) {
	return f.getSecret(ctx, sandboxID, true)
}

func (f *fakeRuntime) getSecret(ctx context.Context, sandboxID string, forCleanup bool) (sandbox.ObservedSecret, error) {
	f.mu.Lock()
	hook := f.onGetSecret
	f.mu.Unlock()
	if hook != nil {
		if obs, err, handled := hook(ctx, sandboxID, forCleanup); handled {
			return obs, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	obs, ok := f.secrets[sandboxID]
	if !ok {
		return sandbox.ObservedSecret{Exists: false, Name: "sbx-" + sandboxID + "-tls"}, nil
	}
	return obs, nil
}

func (f *fakeRuntime) GetPod(ctx context.Context, sandboxID string) (sandbox.ObservedPod, error) {
	return f.getPod(ctx, sandboxID, false)
}

func (f *fakeRuntime) GetPodForCleanup(ctx context.Context, sandboxID string) (sandbox.ObservedPod, error) {
	return f.getPod(ctx, sandboxID, true)
}

func (f *fakeRuntime) getPod(ctx context.Context, sandboxID string, forCleanup bool) (sandbox.ObservedPod, error) {
	f.mu.Lock()
	hook := f.onGetPod
	f.mu.Unlock()
	if hook != nil {
		if obs, err, handled := hook(ctx, sandboxID, forCleanup); handled {
			return obs, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	obs, ok := f.pods[sandboxID]
	if !ok {
		return sandbox.ObservedPod{Exists: false, Name: "sbx-" + sandboxID}, nil
	}
	return obs, nil
}

func (f *fakeRuntime) DeletePod(ctx context.Context, sandboxID, expectedUID string) sandbox.DeleteResult {
	f.mu.Lock()
	hook := f.onDeletePod
	f.mu.Unlock()
	if hook != nil {
		if res, handled := hook(ctx, sandboxID, expectedUID); handled {
			return res
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.podDeletes++
	obs, ok := f.pods[sandboxID]
	if !ok {
		return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: true}
	}
	if !obs.Owned || obs.UID != expectedUID {
		return sandbox.DeleteResult{Outcome: sandbox.OpRejected, UIDMismatch: true}
	}
	delete(f.pods, sandboxID)
	return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: true}
}

func (f *fakeRuntime) DeleteSecret(ctx context.Context, sandboxID, expectedUID string) sandbox.DeleteResult {
	f.mu.Lock()
	hook := f.onDeleteSecret
	f.mu.Unlock()
	if hook != nil {
		if res, handled := hook(ctx, sandboxID, expectedUID); handled {
			return res
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secretDeletes++
	obs, ok := f.secrets[sandboxID]
	if !ok {
		return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: true}
	}
	if !obs.Owned || obs.UID != expectedUID {
		return sandbox.DeleteResult{Outcome: sandbox.OpRejected, UIDMismatch: true}
	}
	delete(f.secrets, sandboxID)
	return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: true}
}

func (f *fakeRuntime) VerifyReady(ctx context.Context, exp sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error) {
	f.mu.Lock()
	hook := f.onVerifyReady
	f.mu.Unlock()
	if hook != nil {
		if resp, err, handled := hook(ctx, exp); handled {
			return resp, err
		}
	}
	nowStr := daemonv1.FormatTimestamp(f.clock.Now())
	return daemonv1.ReadyResponse{
		ProtocolVersion:      daemonv1.ProtocolVersion,
		SandboxID:            exp.SandboxID,
		PodUID:               exp.PodUID,
		DaemonVersion:        "0.1.0",
		Lifecycle:            daemonv1.LifecycleRunning,
		DeadlineAt:           daemonv1.FormatTimestamp(exp.DeadlineAt),
		IdleTimeoutSeconds:   exp.IdleTimeoutSeconds,
		IdleSince:            nowStr,
		ServerTime:           nowStr,
		WorkRoot:             daemonv1.MountWorkRoot,
		WorkspacePreexisting: false,
	}, nil
}

func (f *fakeRuntime) GetDaemonStatus(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.StatusResponse, error) {
	f.mu.Lock()
	hook := f.onDaemonStatus
	f.mu.Unlock()
	if hook != nil {
		if resp, err, handled := hook(ctx, sandboxID, expectedPodUID); handled {
			return resp, err
		}
	}
	nowStr := daemonv1.FormatTimestamp(f.clock.Now())
	return daemonv1.StatusResponse{
		Lifecycle:  daemonv1.LifecycleRunning,
		IdleSince:  nowStr,
		DeadlineAt: daemonv1.FormatTimestamp(f.clock.Now().Add(time.Hour)),
		ServerTime: nowStr,
	}, nil
}

func (f *fakeRuntime) IdleFence(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.IdleFenceResponse, error) {
	f.mu.Lock()
	f.idleFences++
	hook := f.onIdleFence
	f.mu.Unlock()
	if hook != nil {
		if resp, err, handled := hook(ctx, sandboxID, expectedPodUID); handled {
			return resp, err
		}
	}
	nowStr := daemonv1.FormatTimestamp(f.clock.Now())
	return daemonv1.IdleFenceResponse{
		Fenced:    true,
		Reason:    daemonv1.FenceReasonIdleTimeout,
		FencedAt:  nowStr,
		IdleSince: nowStr,
	}, nil
}

func (f *fakeRuntime) StopDaemon(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.StopRequest) (daemonv1.StopResponse, error) {
	f.mu.Lock()
	f.stopCalls = append(f.stopCalls, req.Reason)
	hook := f.onStopDaemon
	f.mu.Unlock()
	if hook != nil {
		if resp, err, handled := hook(ctx, sandboxID, expectedPodUID, req); handled {
			return resp, err
		}
	}
	return daemonv1.StopResponse{
		Accepted:  true,
		Lifecycle: daemonv1.LifecycleStopping,
		Reason:    req.Reason,
		StoppedAt: daemonv1.FormatTimestamp(f.clock.Now()),
	}, nil
}

func (f *fakeRuntime) StreamUpload(ctx context.Context, req sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error) {
	f.mu.Lock()
	hook := f.onStreamUpload
	f.mu.Unlock()
	if hook != nil {
		if resp, status, err, handled := hook(ctx, req); handled {
			return resp, status, err
		}
	}
	return daemonv1.UploadState{}, 0, sandbox.ErrRuntimeDaemonUnreachable
}

func (f *fakeRuntime) GetUpload(ctx context.Context, sandboxID, expectedPodUID, uploadKey string, useCleanupBudget bool) (daemonv1.UploadState, error) {
	f.mu.Lock()
	hook := f.onGetUpload
	f.mu.Unlock()
	if hook != nil {
		if resp, err, handled := hook(ctx, sandboxID, expectedPodUID, uploadKey, useCleanupBudget); handled {
			return resp, err
		}
	}
	return daemonv1.UploadState{}, sandbox.ErrRuntimeDaemonUnreachable
}

func (f *fakeRuntime) FenceUploadAbsent(ctx context.Context, sandboxID, expectedPodUID, uploadKey string, useCleanupBudget bool) (daemonv1.UploadFenceAbsentResponse, error) {
	f.mu.Lock()
	hook := f.onFenceUploadAbsent
	f.mu.Unlock()
	if hook != nil {
		if resp, err, handled := hook(ctx, sandboxID, expectedPodUID, uploadKey, useCleanupBudget); handled {
			return resp, err
		}
	}
	return daemonv1.UploadFenceAbsentResponse{}, sandbox.ErrRuntimeDaemonUnreachable
}

func (f *fakeRuntime) StreamFile(context.Context, string, string, string, time.Duration, time.Duration) (*sandbox.FileStream, error) {
	return nil, sandbox.ErrRuntimeDaemonUnreachable
}

func (f *fakeRuntime) StreamExport(ctx context.Context, sandboxID, expectedPodUID string, req []byte, maxDuration, idleTimeout time.Duration) (*sandbox.ExportStream, error) {
	f.mu.Lock()
	hook := f.onStreamExport
	f.mu.Unlock()
	if hook != nil {
		if stream, err, handled := hook(ctx, sandboxID, expectedPodUID, req, maxDuration, idleTimeout); handled {
			return stream, err
		}
	}
	return nil, sandbox.ErrRuntimeDaemonUnreachable
}

func (f *fakeRuntime) SubmitExec(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.ExecRequest, gwCreds *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error) {
	f.mu.Lock()
	hook := f.onSubmitExec
	f.mu.Unlock()
	if hook != nil {
		if resp, status, err, handled := hook(ctx, sandboxID, expectedPodUID, req, gwCreds); handled {
			return resp, status, err
		}
	}
	return daemonv1.ExecState{}, 0, sandbox.ErrRuntimeDaemonUnreachable
}

func (f *fakeRuntime) ListExecs(ctx context.Context, sandboxID, expectedPodUID string, useCleanupBudget bool) ([]daemonv1.ExecState, error) {
	f.mu.Lock()
	hook := f.onListExecs
	f.mu.Unlock()
	if hook != nil {
		if items, err, handled := hook(ctx, sandboxID, expectedPodUID, useCleanupBudget); handled {
			return items, err
		}
	}
	return nil, sandbox.ErrRuntimeDaemonUnreachable
}

func (f *fakeRuntime) GetExec(ctx context.Context, sandboxID, expectedPodUID, execID string, waitMs int, useCleanupBudget bool) (daemonv1.ExecState, error) {
	f.mu.Lock()
	hook := f.onGetExec
	f.mu.Unlock()
	if hook != nil {
		if resp, err, handled := hook(ctx, sandboxID, expectedPodUID, execID, waitMs, useCleanupBudget); handled {
			return resp, err
		}
	}
	return daemonv1.ExecState{}, sandbox.ErrRuntimeDaemonUnreachable
}

func (f *fakeRuntime) FenceExecAbsent(ctx context.Context, sandboxID, expectedPodUID, execID string, useCleanupBudget bool) (daemonv1.ExecFenceAbsentResponse, error) {
	f.mu.Lock()
	hook := f.onFenceExecAbsent
	f.mu.Unlock()
	if hook != nil {
		if resp, err, handled := hook(ctx, sandboxID, expectedPodUID, execID, useCleanupBudget); handled {
			return resp, err
		}
	}
	return daemonv1.ExecFenceAbsentResponse{}, sandbox.ErrRuntimeDaemonUnreachable
}

func (f *fakeRuntime) KillExec(ctx context.Context, sandboxID, expectedPodUID, execID string, graceSec int) (daemonv1.ExecState, int, error) {
	f.mu.Lock()
	hook := f.onKillExec
	f.mu.Unlock()
	if hook != nil {
		if resp, status, err, handled := hook(ctx, sandboxID, expectedPodUID, execID, graceSec); handled {
			return resp, status, err
		}
	}
	return daemonv1.ExecState{}, 0, sandbox.ErrRuntimeDaemonUnreachable
}

func (f *fakeRuntime) ReadExecLogs(ctx context.Context, sandboxID, expectedPodUID, execID, stream string, offset, maxBytes int64) (sandbox.ExecLogSlice, error) {
	f.mu.Lock()
	hook := f.onReadExecLogs
	f.mu.Unlock()
	if hook != nil {
		if slice, err, handled := hook(ctx, sandboxID, expectedPodUID, execID, stream, offset, maxBytes); handled {
			return slice, err
		}
	}
	return sandbox.ExecLogSlice{}, sandbox.ErrRuntimeDaemonUnreachable
}

func defaultTemplate() sandbox.TemplateSpec {
	return sandbox.TemplateSpec{
		Name:              "ubuntu-node-offline",
		Platform:          sandbox.PlatformLinuxAMD64,
		ImageDigest:       testTemplateImage,
		DaemonImageDigest: testDaemonImage,
		UID:               1000,
		GID:               1000,
		DefaultWorkdir:    "/work/workspace",
		DefaultNetwork:    sandbox.NetworkNone,
		ResourceProfile:   sandbox.ResourceProfileStandard,
		DefaultEnv:        map[string]string{"LANG": "C.UTF-8"},
	}
}

type testOptions struct {
	sandbox.Options
	Callers   []sandbox.CallerPolicy
	Templates []sandbox.TemplateSpec
}

func setAssets(t *testing.T, store sandbox.Store, templates []sandbox.TemplateSpec) {
	t.Helper()
	ctx := t.Context()
	if len(templates) == 0 {
		return
	}
	d, err := store.GetSandboxDaemon(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d.ImageDigest == nil || *d.ImageDigest != templates[0].DaemonImageDigest {
		if _, err := store.PutSandboxDaemon(ctx, templates[0].DaemonImageDigest, d.Revision); err != nil {
			t.Fatal(err)
		}
	}
	current, err := store.ListManagedSandboxTemplates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]sandbox.ManagedTemplate, len(current))
	for _, c := range current {
		byName[c.Name] = c
	}
	for _, tmpl := range templates {
		managed := sandbox.ManagedTemplate{
			Name:            tmpl.Name,
			Platform:        tmpl.Platform,
			ImageDigest:     tmpl.ImageDigest,
			UID:             tmpl.UID,
			GID:             tmpl.GID,
			DefaultWorkdir:  tmpl.DefaultWorkdir,
			DefaultNetwork:  tmpl.DefaultNetwork,
			ResourceProfile: tmpl.ResourceProfile,
			DefaultEnv:      tmpl.DefaultEnv,
			Enabled:         true,
		}
		if cur, ok := byName[tmpl.Name]; ok {
			env := managed.DefaultEnv
			if env == nil {
				env = map[string]string{}
			}
			if _, err := store.UpdateSandboxTemplate(ctx, tmpl.Name, sandbox.TemplatePatch{
				Revision:        cur.Revision,
				Platform:        &managed.Platform,
				ImageDigest:     &managed.ImageDigest,
				UID:             &managed.UID,
				GID:             &managed.GID,
				DefaultWorkdir:  &managed.DefaultWorkdir,
				DefaultNetwork:  &managed.DefaultNetwork,
				ResourceProfile: &managed.ResourceProfile,
				DefaultEnv:      &env,
				Enabled:         &managed.Enabled,
			}); err != nil {
				t.Fatal(err)
			}
			delete(byName, tmpl.Name)
		} else if _, err := store.CreateSandboxTemplate(ctx, managed); err != nil {
			t.Fatal(err)
		}
	}
	for _, cur := range byName {
		if cur.Enabled {
			disabled := false
			if _, err := store.UpdateSandboxTemplate(ctx, cur.Name, sandbox.TemplatePatch{
				Revision: cur.Revision,
				Enabled:  &disabled,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func setCallers(t *testing.T, store sandbox.Store, policies []sandbox.CallerPolicy) {
	t.Helper()
	ctx := t.Context()
	current, err := store.ListSandboxCallers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	revisions := make(map[string]int64)
	for _, c := range current {
		revisions[c.CallerID] = c.Revision
	}
	for _, p := range policies {
		change := sandbox.CallerChange{CallerID: p.CallerID, Revision: revisions[p.CallerID], Policy: &p, Enabled: true}
		if change.Revision == 0 {
			digest := sha256.Sum256([]byte(p.CallerID))
			change.AddDigest = &digest
		}
		if _, _, err := store.ChangeSandboxCaller(ctx, change); err != nil {
			t.Fatal(err)
		}
		delete(revisions, p.CallerID)
	}
	for _, c := range current {
		if revisions[c.CallerID] > 0 {
			if _, _, err := store.ChangeSandboxCaller(ctx, sandbox.CallerChange{CallerID: c.CallerID, Revision: c.Revision, Policy: &c.CallerPolicy, Enabled: false}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func newTestService(t *testing.T, store *sqlite.Store, rt *fakeRuntime, clock *fakeClock, optsFn func(*testOptions)) *sandbox.Service {
	t.Helper()
	opts := testOptions{Options: sandbox.Options{
		GlobalMaxActive:        4,
		GlobalMaxQueued:        8,
		PollInterval:           20 * time.Millisecond,
		UnresolvedPollInterval: 30 * time.Second,
		UnresolvedWindow:       30 * time.Second,
		Now:                    clock.Now,
	}, Callers: []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 4}, {CallerID: "caller-b", MaxActive: 2, MaxQueued: 4}}, Templates: []sandbox.TemplateSpec{defaultTemplate()}}
	if optsFn != nil {
		optsFn(&opts)
	}
	setCallers(t, store, opts.Callers)
	setAssets(t, store, opts.Templates)
	svc, err := sandbox.New(store, rt, opts.Options)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func stepAndWait(ctx context.Context, svc *sandbox.Service, rounds int) {
	for range rounds {
		svc.Step(ctx)
		svc.WaitIdle()
	}
}

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

type unavailablePolicyStore struct{ sandbox.Store }

func (unavailablePolicyStore) ActiveSandboxCaller(context.Context, string) (sandbox.CallerPolicy, error) {
	return sandbox.CallerPolicy{}, errors.New("policy read interrupted")
}

func TestSandboxProvisioningRechecksAfterSecretAndPreservesReadFailure(t *testing.T) {
	ctx := t.Context()
	store, _ := sqlitetest.New(t)
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)
	svc := newTestService(t, store, rt, clock, nil)
	sb, _, err := svc.Create(ctx, "caller-a", "policy", sandbox.CreateRequest{Template: defaultTemplate().Name})
	if err != nil {
		t.Fatal(err)
	}
	paused, err := sandbox.New(unavailablePolicyStore{store}, rt, sandbox.Options{GlobalMaxActive: 2, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, paused, 1)
	row, err := store.GetSandboxInternal(ctx, sb.ID)
	if err != nil || row.State != sandbox.StateProvisioning || rt.secretCreates != 0 {
		t.Fatalf("read failure did not pause provisioning: %s %v", row.State, err)
	}
	rt.onCreateSecret = func(ctx context.Context, _, _ string, _ time.Time, _ string) (sandbox.CreateResult, bool) {
		if _, err := svc.UpdateCaller(ctx, sandbox.CallerPolicy{CallerID: "caller-a"}, false, 1); err != nil {
			t.Errorf("disable: %v", err)
		}
		return sandbox.CreateResult{}, false
	}
	stepAndWait(ctx, svc, 4)
	row, err = store.GetSandboxInternal(ctx, sb.ID)
	if err != nil || row.State != sandbox.StateTerminated || !row.SecretCleaned || rt.secretCreates != 1 || rt.podCreates != 0 {
		t.Fatalf("disabled during Secret: %s secrets=%d pods=%d err=%v", row.State, rt.secretCreates, rt.podCreates, err)
	}
}

func TestCanonicalFingerprintAndOldDefaultsReplay(t *testing.T) {
	// 1. Exact vector matching contracts/sandbox/http/slice-a-examples.md 1A-1.
	defaults := sandbox.RequestDefaults{
		ResourceProfile:            sandbox.ResourceProfileStandard,
		Network:                    sandbox.NetworkNone,
		QueueTimeoutSeconds:        sandbox.DefaultQueueTimeoutSeconds,
		ProvisioningTimeoutSeconds: sandbox.DefaultProvisioningTimeoutSeconds,
		IdleTimeoutSeconds:         sandbox.DefaultIdleTimeoutSeconds,
		TTLSeconds:                 sandbox.DefaultTTLSeconds,
	}
	fpOmitted, err := sandbox.ComputeCreateFingerprint(sandbox.CreateRequest{
		Template: "ubuntu-node-offline",
		Network:  strPtr("none"),
	}, defaults)
	if err != nil {
		t.Fatal(err)
	}
	const wantExample1A1 = "sha256:2e6035c7277bfbaa17f2fdf6fd6e3b44ce1d149f31d63f71c935dc5cc8f44048"
	if fpOmitted != wantExample1A1 {
		t.Fatalf("example 1A-1 fingerprint=%s, want %s", fpOmitted, wantExample1A1)
	}

	// Explicit defaults must match omitted defaults identically.
	fpExplicit, err := sandbox.ComputeCreateFingerprint(sandbox.CreateRequest{
		Template:                   "ubuntu-node-offline",
		ResourceProfile:            strPtr("standard"),
		Network:                    strPtr("none"),
		QueueTimeoutSeconds:        intPtr(300),
		ProvisioningTimeoutSeconds: intPtr(120),
		IdleTimeoutSeconds:         intPtr(300),
		TTLSeconds:                 intPtr(1800),
		Labels:                     map[string]string{},
	}, defaults)
	if err != nil || fpExplicit != fpOmitted {
		t.Fatalf("explicit default mismatch: %s vs %s err=%v", fpExplicit, fpOmitted, err)
	}

	// 2. Old defaults vs old explicit override + template removal/quota 0 replay.
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)
	svc := newTestService(t, store, rt, clock, nil)

	// Create with explicit ttlSeconds=3600 (overriding default 1800) and HTML chars in label.
	first, created, err := svc.Create(ctx, "caller-a", "key-ttl", sandbox.CreateRequest{
		Template:   "ubuntu-node-offline",
		TTLSeconds: intPtr(3600),
		Labels:     map[string]string{"expr": "a<b&c>d"},
	})
	if err != nil || !created {
		t.Fatalf("create failed: created=%v err=%v", created, err)
	}

	// Replaying with ttlSeconds OMITTED fills from original default (1800), NOT original explicit (3600) -> 409!
	if _, _, err := svc.Create(ctx, "caller-a", "key-ttl", sandbox.CreateRequest{
		Template: "ubuntu-node-offline",
		Labels:   map[string]string{"expr": "a<b&c>d"},
	}); !errors.Is(err, sandbox.ErrIdempotencyConflict) {
		t.Fatalf("omitting previously overridden ttlSeconds must conflict, got %v", err)
	}

	// Simulate CP restart with template updated AND caller quota lowered to 0: replay with original args still returns 200!
	svcAfterUpdate := newTestService(t, store, rt, clock, func(o *testOptions) {
		o.Callers = []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 0, MaxQueued: 0}}
		updated := defaultTemplate()
		updated.ImageDigest = "registry.example.internal/sandbox/ubuntu-node@sha256:9999999999999999999999999999999999999999999999999999999999999999"
		o.Templates = []sandbox.TemplateSpec{updated}
	})
	replayed, created2, err := svcAfterUpdate.Create(ctx, "caller-a", "key-ttl", sandbox.CreateRequest{
		Template:           "ubuntu-node-offline",
		TTLSeconds:         intPtr(3600),
		IdleTimeoutSeconds: intPtr(300), // explicitly passing original default
		Labels:             map[string]string{"expr": "a<b&c>d"},
	})
	if err != nil || created2 || replayed.ID != first.ID || replayed.TemplateSnapshot.ImageDigest != testTemplateImage {
		t.Fatalf("replay after template/quota update failed: created=%v id=%s snap=%s err=%v", created2, replayed.ID, replayed.TemplateSnapshot.ImageDigest, err)
	}
}

func TestQuotasQueueingDequeueFairnessAndRevocation(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)
	svc := newTestService(t, store, rt, clock, func(o *testOptions) {
		o.GlobalMaxActive = 2
		o.GlobalMaxQueued = 3
		o.Callers = []sandbox.CallerPolicy{
			{CallerID: "caller-a", MaxActive: 1, MaxQueued: 2},
			{CallerID: "caller-b", MaxActive: 1, MaxQueued: 2},
			{CallerID: "caller-zero", MaxActive: 0, MaxQueued: 2},
		}
	})

	// Permanent quota exceeded (0 active) -> 422 ErrQuotaExceeded.
	if _, _, err := svc.Create(ctx, "caller-zero", "k-zero", sandbox.CreateRequest{Template: "ubuntu-node-offline"}); !errors.Is(err, sandbox.ErrQuotaExceeded) {
		t.Fatalf("0 active caller got %v, want ErrQuotaExceeded", err)
	}

	// Caller A submits 3: 1st queued, 2nd queued, 3rd hits callerMaxQueued=2 -> 429 ErrQueueFull.
	a1, _, err := svc.Create(ctx, "caller-a", "a1", sandbox.CreateRequest{Template: "ubuntu-node-offline", QueueTimeoutSeconds: intPtr(30)})
	if err != nil {
		t.Fatal(err)
	}
	a2, _, err := svc.Create(ctx, "caller-a", "a2", sandbox.CreateRequest{Template: "ubuntu-node-offline", QueueTimeoutSeconds: intPtr(60)})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Create(ctx, "caller-a", "a3", sandbox.CreateRequest{Template: "ubuntu-node-offline"}); !errors.Is(err, sandbox.ErrQueueFull) {
		t.Fatalf("caller queue full got %v, want ErrQueueFull", err)
	}

	// Caller B submits 1 (fits globalMaxQueued=3).
	b1, _, err := svc.Create(ctx, "caller-b", "b1", sandbox.CreateRequest{Template: "ubuntu-node-offline", TTLSeconds: intPtr(60), ProvisioningTimeoutSeconds: intPtr(120)})
	if err != nil {
		t.Fatal(err)
	}

	// Step: a1 dequeues (fills caller-a active=1), a2 MUST be skipped (caller-a saturated), b1 dequeues (no head-of-line starvation!).
	stepAndWait(ctx, svc, 2)
	gotA1, _ := svc.Get(ctx, "caller-a", a1.ID)
	gotA2, _ := svc.Get(ctx, "caller-a", a2.ID)
	gotB1, _ := svc.Get(ctx, "caller-b", b1.ID)
	if gotA1.State != sandbox.StateReady || gotA2.State != sandbox.StateQueued || gotB1.State != sandbox.StateReady {
		t.Fatalf("unexpected states: a1=%s a2=%s b1=%s", gotA1.State, gotA2.State, gotB1.State)
	}
	// Verify b1 provisioning deadline was capped at min(dequeuedAt + 120s, deadlineAt = dequeuedAt + 60s).
	b1Internal, _ := store.GetSandboxInternal(ctx, b1.ID)
	if b1Internal.ProvisioningDeadlineAt != b1Internal.DeadlineAt {
		t.Fatalf("provisioning deadline not capped by ttl: prov=%s deadline=%s", b1Internal.ProvisioningDeadlineAt, b1Internal.DeadlineAt)
	}

	// Cancel a2 while queued -> 200 cancelled_in_queue, zero K8s calls.
	beforeCreates := rt.secretCreates
	delA2, status, err := svc.Delete(ctx, "caller-a", a2.ID)
	if err != nil || status != http.StatusOK || delA2.State != sandbox.StateCancelled || delA2.TerminationReason == nil || *delA2.TerminationReason != sandbox.ReasonCancelledInQueue {
		t.Fatalf("queued delete: status=%d view=%+v err=%v", status, delA2, err)
	}
	if rt.secretCreates != beforeCreates {
		t.Fatal("cancelled queued sandbox created resources")
	}

	// Test queue timeout and revoked caller not dequeued:
	// Create a4 while a1 still occupies caller-a's only active slot, then delete a1 and
	// restart CP with caller-a removed BEFORE a1 finishes terminating and frees the slot!
	a4, _, err := svc.Create(ctx, "caller-a", "a4-revoked", sandbox.CreateRequest{Template: "ubuntu-node-offline", QueueTimeoutSeconds: intPtr(15)})
	if err != nil {
		t.Fatal(err)
	}
	_, _, _ = svc.Delete(ctx, "caller-a", a1.ID)
	svcRevoked := newTestService(t, store, rt, clock, func(o *testOptions) {
		o.Callers = []sandbox.CallerPolicy{{CallerID: "caller-b", MaxActive: 2, MaxQueued: 4}}
	})
	// svcRevoked must finish cleaning up a1, yet refuse to dequeue a4 because caller-a is no longer authorized.
	stepAndWait(ctx, svcRevoked, 3)
	a1Row, _ := store.GetSandboxInternal(ctx, a1.ID)
	if a1Row.State != sandbox.StateTerminated {
		t.Fatalf("a1 should still finish cleanup after caller-a revoked, got %s", a1Row.State)
	}
	a4Row, _ := store.GetSandboxInternal(ctx, a4.ID)
	if a4Row.State != sandbox.StateQueued {
		t.Fatalf("revoked caller sandbox should not dequeue, got %s", a4Row.State)
	}
	clock.Advance(20 * time.Second)
	stepAndWait(ctx, svcRevoked, 1)
	a4Row, _ = store.GetSandboxInternal(ctx, a4.ID)
	if a4Row.State != sandbox.StateCancelled || a4Row.TerminationReason != sandbox.ReasonQueueTimeout {
		t.Fatalf("expired queued sandbox: state=%s reason=%s", a4Row.State, a4Row.TerminationReason)
	}
}

func TestGroup3RestartReconnectWrongIdentityAndPodLoss(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)
	svc1 := newTestService(t, store, rt, clock, nil)

	sbx, _, err := svc1.Create(ctx, "caller-a", "k-reconnect", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
	if err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, svc1, 2)
	readyView, _ := svc1.Get(ctx, "caller-a", sbx.ID)
	if readyView.State != sandbox.StateReady || readyView.PodUID == nil {
		t.Fatalf("expected ready with podUid, got %+v", readyView)
	}
	origPodUID := *readyView.PodUID
	if rt.podCreates != 1 {
		t.Fatalf("expected 1 pod create, got %d", rt.podCreates)
	}

	// Restart CP (new Service on same SQLite + same Runtime): reconnects to original UID, zero second Pod!
	svc2 := newTestService(t, store, rt, clock, nil)
	var polls atomic.Int32
	rt.onDaemonStatus = func(context.Context, string, string) (daemonv1.StatusResponse, error, bool) {
		polls.Add(1)
		return daemonv1.StatusResponse{}, nil, false
	}
	// Both nudges and ticks drive Step. Restart probes immediately, not on every wakeup.
	stepAndWait(ctx, svc2, 1)
	clock.Advance(4 * time.Second)
	stepAndWait(ctx, svc2, 10)
	if polls.Load() != 1 {
		t.Fatalf("ready status calls during wakeup burst = %d, want 1", polls.Load())
	}
	clock.Advance(time.Second)
	afterRestart, _ := svc2.Get(ctx, "caller-a", sbx.ID)
	if afterRestart.State != sandbox.StateReady || afterRestart.PodUID == nil || *afterRestart.PodUID != origPodUID || rt.podCreates != 1 {
		t.Fatalf("restart should preserve ready original UID without creating second Pod: %+v creates=%d", afterRestart, rt.podCreates)
	}

	// Pod disappears externally -> pod_lost, NEVER rebuilds a replacement Pod.
	rt.mu.Lock()
	delete(rt.pods, sbx.ID)
	rt.mu.Unlock()
	stepAndWait(ctx, svc2, 3)
	lostView, _ := svc2.Get(ctx, "caller-a", sbx.ID)
	if lostView.State != sandbox.StateTerminated || lostView.TerminationReason == nil || *lostView.TerminationReason != sandbox.ReasonPodLost || rt.podCreates != 1 {
		t.Fatalf("expected terminated(pod_lost) with no rebuild, got %+v creates=%d", lostView, rt.podCreates)
	}

	// Wrong identity during VerifyReady -> NEVER publishes ready, cleans up.
	rt.mu.Lock()
	rt.onVerifyReady = func(context.Context, sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error, bool) {
		return daemonv1.ReadyResponse{}, sandbox.ErrRuntimeTLSIdentity, true
	}
	rt.mu.Unlock()
	bad, _, err := svc2.Create(ctx, "caller-a", "k-bad-id", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
	if err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, svc2, 3)
	badView, _ := svc2.Get(ctx, "caller-a", bad.ID)
	if badView.State != sandbox.StateTerminated || badView.ReadyAt != nil || badView.TerminationReason == nil || *badView.TerminationReason != sandbox.ReasonProvisioningFailed {
		t.Fatalf("wrong identity must fail provisioning without ready: %+v", badView)
	}

	rt.onVerifyReady = func(context.Context, sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error, bool) {
		return daemonv1.ReadyResponse{}, &sandbox.DaemonAPIError{
			StatusCode: 409, Body: daemonv1.ErrorResponse{Code: daemonv1.ErrCodeDeadlineExpired},
		}, true
	}
	expired, _, err := svc2.Create(ctx, "caller-a", "k-ready-expired", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
	if err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, svc2, 3)
	if v, err := svc2.Get(ctx, "caller-a", expired.ID); err != nil || v.ReadyAt != nil || v.TerminationReason == nil || *v.TerminationReason != sandbox.ReasonDeadlineExceeded {
		t.Fatalf("daemon deadline before CP clock must win: %+v, err=%v", v, err)
	}
}

func TestGroup4PendingTimeoutIdleFenceVsBusyAndOfflineAttribution(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)
	svc := newTestService(t, store, rt, clock, nil)

	// 4a. Long Pending crossing provisioningTimeout -> never late ready, transitions to provisioning_timeout.
	rt.mu.Lock()
	rt.onCreatePod = func(_ context.Context, spec sandbox.PodSpec) (sandbox.CreateResult, bool) {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		rt.podCreates++
		uid := fmt.Sprintf("pod-pending-%d", rt.uidSeq.Add(1))
		rt.pods[spec.SandboxID] = sandbox.ObservedPod{
			Exists: true, Name: "sbx-" + spec.SandboxID, UID: uid,
			Phase: sandbox.PodPhasePending, Owned: true, CreationID: spec.CreationID,
		}
		return sandbox.CreateResult{Name: "sbx-" + spec.SandboxID, UID: uid, Outcome: sandbox.OpSucceeded}, true
	}
	rt.mu.Unlock()

	pend, _, err := svc.Create(ctx, "caller-a", "k-pending", sandbox.CreateRequest{
		Template:                   "ubuntu-node-offline",
		ProvisioningTimeoutSeconds: intPtr(30),
	})
	if err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, svc, 2)
	// Advance past provisioning timeout, then even make Pod Running -> must NOT become ready!
	clock.Advance(35 * time.Second)
	rt.mu.Lock()
	p := rt.pods[pend.ID]
	p.Phase = sandbox.PodPhaseRunning
	p.IP = "10.244.0.11"
	rt.pods[pend.ID] = p
	rt.onCreatePod = nil
	rt.mu.Unlock()
	stepAndWait(ctx, svc, 3)
	pendView, _ := svc.Get(ctx, "caller-a", pend.ID)
	if pendView.State != sandbox.StateTerminated || pendView.ReadyAt != nil || pendView.TerminationReason == nil || *pendView.TerminationReason != sandbox.ReasonProvisioningTimeout {
		t.Fatalf("long pending must time out without late ready: %+v", pendView)
	}

	// 4b. Busy / unreachable daemon is NOT idle_timeout; read-only GET does not extend idle; atomic idle_fence wins.
	idleStarted := clock.Now()
	idleSbx, _, err := svc.Create(ctx, "caller-a", "k-idle", sandbox.CreateRequest{
		Template:           "ubuntu-node-offline",
		IdleTimeoutSeconds: intPtr(30),
	})
	if err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, svc, 2)

	// Advance past 30s idle; first simulate BUSY on IdleFence -> must stay ready!
	clock.Advance(40 * time.Second)
	rt.mu.Lock()
	rt.onDaemonStatus = func(context.Context, string, string) (daemonv1.StatusResponse, error, bool) {
		return daemonv1.StatusResponse{
			Lifecycle:  daemonv1.LifecycleRunning,
			IdleSince:  daemonv1.FormatTimestamp(idleStarted),
			ServerTime: daemonv1.FormatTimestamp(clock.Now()),
			DeadlineAt: daemonv1.FormatTimestamp(idleStarted.Add(time.Hour)),
		}, nil, true
	}
	rt.onIdleFence = func(context.Context, string, string) (daemonv1.IdleFenceResponse, error, bool) {
		return daemonv1.IdleFenceResponse{}, &sandbox.DaemonAPIError{
			StatusCode: 409,
			Body:       daemonv1.ErrorResponse{Code: daemonv1.ErrCodeBusy, Message: "busy"},
		}, true
	}
	rt.mu.Unlock()
	// Repeated read-only GETs must not touch daemon or extend idle.
	if _, err := svc.Get(ctx, "caller-a", idleSbx.ID); err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, svc, 1)
	if v, _ := svc.Get(ctx, "caller-a", idleSbx.ID); v.State != sandbox.StateReady {
		t.Fatalf("409 BUSY on idle-fence must keep sandbox ready, got %+v", v)
	}

	// Next simulate daemon unreachable -> still ready (not pod_lost, not idle_timeout).
	rt.mu.Lock()
	rt.onDaemonStatus = func(context.Context, string, string) (daemonv1.StatusResponse, error, bool) {
		return daemonv1.StatusResponse{}, sandbox.ErrRuntimeDaemonUnreachable, true
	}
	rt.mu.Unlock()
	clock.Advance(5 * time.Second)
	stepAndWait(ctx, svc, 1)
	if v, _ := svc.Get(ctx, "caller-a", idleSbx.ID); v.State != sandbox.StateReady {
		t.Fatalf("unreachable daemon must not terminate sandbox, got %+v", v)
	}

	// Next simulate K8s API error -> NOT pod_lost.
	rt.mu.Lock()
	rt.onGetPod = func(context.Context, string, bool) (sandbox.ObservedPod, error, bool) {
		return sandbox.ObservedPod{}, errors.New("apiserver temporary 500"), true
	}
	rt.mu.Unlock()
	clock.Advance(5 * time.Second)
	stepAndWait(ctx, svc, 1)
	if v, _ := svc.Get(ctx, "caller-a", idleSbx.ID); v.State != sandbox.StateReady {
		t.Fatalf("transient K8s error must not treat Pod as absent, got %+v", v)
	}

	// Now allow IdleFence to succeed atomically -> transitions to idle_timeout and sends reclaim_idle_fenced!
	rt.mu.Lock()
	rt.onGetPod = nil
	rt.onDaemonStatus = func(context.Context, string, string) (daemonv1.StatusResponse, error, bool) {
		return daemonv1.StatusResponse{
			Lifecycle:  daemonv1.LifecycleRunning,
			IdleSince:  daemonv1.FormatTimestamp(idleStarted),
			ServerTime: daemonv1.FormatTimestamp(clock.Now()),
			DeadlineAt: daemonv1.FormatTimestamp(idleStarted.Add(time.Hour)),
		}, nil, true
	}
	rt.onIdleFence = nil
	rt.mu.Unlock()
	clock.Advance(5 * time.Second)
	stepAndWait(ctx, svc, 3)
	idleDone, _ := svc.Get(ctx, "caller-a", idleSbx.ID)
	if idleDone.State != sandbox.StateTerminated || idleDone.TerminationReason == nil || *idleDone.TerminationReason != sandbox.ReasonIdleTimeout {
		t.Fatalf("expected terminated(idle_timeout), got %+v", idleDone)
	}

	// 4c. Offline attribution: OOMKilled before deadlineAt, CP recovers AFTER deadlineAt -> MUST stay oom_killed!
	rt.mu.Lock()
	rt.onDaemonStatus = nil
	rt.mu.Unlock()
	oomSbx, _, err := svc.Create(ctx, "caller-a", "k-oom-offline", sandbox.CreateRequest{
		Template:   "ubuntu-node-offline",
		TTLSeconds: intPtr(60),
	})
	if err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, svc, 2)
	oomTime := clock.Now().Add(20 * time.Second)
	rt.mu.Lock()
	oomPod := rt.pods[oomSbx.ID]
	oomPod.Phase = sandbox.PodPhaseFailed
	oomPod.ContainerTerminated = true
	oomPod.TerminationReason = "OOMKilled"
	oomPod.ExitCode = 137
	oomPod.FinishedAt = oomTime
	rt.pods[oomSbx.ID] = oomPod
	rt.mu.Unlock()

	// CP restarts 120s later (past deadlineAt = 60s): kubelet OOMKilled MUST win over wall clock!
	clock.Advance(120 * time.Second)
	svcRestarted := newTestService(t, store, rt, clock, nil)
	stepAndWait(ctx, svcRestarted, 3)
	oomDone, _ := svcRestarted.Get(ctx, "caller-a", oomSbx.ID)
	if oomDone.State != sandbox.StateTerminated || oomDone.TerminationReason == nil || *oomDone.TerminationReason != sandbox.ReasonOOMKilled {
		t.Fatalf("earlier OOMKilled must not be overwritten by recovery wall clock: %+v", oomDone)
	}

	// 4d. Offline normal deadline: daemon exits with code 124 while CP offline -> deadline_exceeded.
	dlSbx, _, err := svcRestarted.Create(ctx, "caller-a", "k-exit-124", sandbox.CreateRequest{
		Template:   "ubuntu-node-offline",
		TTLSeconds: intPtr(60),
	})
	if err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, svcRestarted, 2)
	dlTime := clock.Now().Add(60 * time.Second)
	rt.mu.Lock()
	dlPod := rt.pods[dlSbx.ID]
	dlPod.Phase = sandbox.PodPhaseFailed
	dlPod.ContainerTerminated = true
	dlPod.ExitCode = daemonv1.ExitCodeDeadlineExceeded
	dlPod.FinishedAt = dlTime
	rt.pods[dlSbx.ID] = dlPod
	rt.mu.Unlock()
	clock.Advance(90 * time.Second)
	svcRestarted2 := newTestService(t, store, rt, clock, nil)
	stepAndWait(ctx, svcRestarted2, 3)
	dlDone, _ := svcRestarted2.Get(ctx, "caller-a", dlSbx.ID)
	if dlDone.State != sandbox.StateTerminated || dlDone.TerminationReason == nil || *dlDone.TerminationReason != sandbox.ReasonDeadlineExceeded {
		t.Fatalf("exit code 124 must attribute deadline_exceeded: %+v", dlDone)
	}
}

func TestGroup8ABlockedCreateDeleteCrashUnresolvedAndCleanupOrder(t *testing.T) {
	ctx := context.Background()

	t.Run("blocked Secret create + DELETE + concurrent other ID cleanup isolation", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, func(o *testOptions) {
			o.ProvisionConcurrency = 1 // Fill provision pool with blocked Secret create!
			o.CleanupConcurrency = 1   // Cleanup pool MUST stay independent!
		})

		// First create and ready a second sandbox on caller-b to verify cleanup isn't blocked when provisionSem is full.
		other, _, err := svc.Create(ctx, "caller-b", "k-other", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 2)

		entered := make(chan struct{})
		release := make(chan struct{})
		rt.mu.Lock()
		rt.onCreateSecret = func(_ context.Context, sandboxID, creationID string, _ time.Time, _ string) (sandbox.CreateResult, bool) {
			close(entered)
			<-release
			rt.mu.Lock()
			defer rt.mu.Unlock()
			rt.secretCreates++
			uid := "sec-late-1"
			rt.secrets[sandboxID] = sandbox.ObservedSecret{Exists: true, Name: "sbx-" + sandboxID + "-tls", UID: uid, Owned: true, CreationID: creationID}
			return sandbox.CreateResult{Name: "sbx-" + sandboxID + "-tls", UID: uid, Outcome: sandbox.OpSucceeded}, true
		}
		rt.mu.Unlock()

		blocked, _, err := svc.Create(ctx, "caller-a", "k-sec-block", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
		if err != nil {
			t.Fatal(err)
		}
		svc.Step(ctx)
		<-entered // provisionSem is now 100% occupied!

		// DELETE blocked sandbox returns 202 immediately without waiting for K8s.
		delView, status, err := svc.Delete(ctx, "caller-a", blocked.ID)
		if err != nil || status != http.StatusAccepted || delView.State != sandbox.StateTerminating || delView.TerminationReason == nil || *delView.TerminationReason != sandbox.ReasonCancelledDuringProvisioning {
			t.Fatalf("DELETE while Secret blocked: status=%d view=%+v err=%v", status, delView, err)
		}

		// Meanwhile DELETE and clean up `other` MUST succeed while `blocked` still holds provisionSem!
		_, _, err = svc.Delete(ctx, "caller-b", other.ID)
		if err != nil {
			t.Fatal(err)
		}
		svc.Step(ctx)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			v, _ := svc.Get(ctx, "caller-b", other.ID)
			if v.State == sandbox.StateTerminated {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if v, _ := svc.Get(ctx, "caller-b", other.ID); v.State != sandbox.StateTerminated {
			t.Fatalf("other ID cleanup was starved by blocked provisioning: %+v", v)
		}

		// Now unblock late Secret creation: must NOT create Pod, must NOT ready, must delete late Secret and finalize.
		close(release)
		svc.WaitIdle()
		stepAndWait(ctx, svc, 3)

		finalView, _ := svc.Get(ctx, "caller-a", blocked.ID)
		if finalView.State != sandbox.StateTerminated || finalView.ReadyAt != nil || finalView.TerminationReason == nil || *finalView.TerminationReason != sandbox.ReasonCancelledDuringProvisioning {
			t.Fatalf("late Secret not cleanly converged: %+v", finalView)
		}
		rt.mu.Lock()
		if len(rt.secrets) != 0 || len(rt.pods) != 0 || rt.podCreates != 1 {
			t.Fatalf("leaked resources or unexpected pod create: secrets=%d pods=%d podCreates=%d", len(rt.secrets), len(rt.pods), rt.podCreates)
		}
		rt.mu.Unlock()
	})

	t.Run("blocked Pod create + DELETE -> never ready, deletes Pod then Secret", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, nil)

		entered := make(chan struct{})
		release := make(chan struct{})
		rt.mu.Lock()
		rt.onCreatePod = func(_ context.Context, spec sandbox.PodSpec) (sandbox.CreateResult, bool) {
			close(entered)
			<-release
			rt.mu.Lock()
			defer rt.mu.Unlock()
			rt.podCreates++
			uid := "pod-late-1"
			rt.pods[spec.SandboxID] = sandbox.ObservedPod{Exists: true, Name: "sbx-" + spec.SandboxID, UID: uid, IP: "10.244.0.9", Phase: sandbox.PodPhaseRunning, Owned: true, CreationID: spec.CreationID}
			return sandbox.CreateResult{Name: "sbx-" + spec.SandboxID, UID: uid, Outcome: sandbox.OpSucceeded}, true
		}
		rt.mu.Unlock()

		sbx, _, err := svc.Create(ctx, "caller-a", "k-pod-block", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
		if err != nil {
			t.Fatal(err)
		}
		svc.Step(ctx)
		<-entered

		delView, status, err := svc.Delete(ctx, "caller-a", sbx.ID)
		if err != nil || status != http.StatusAccepted || delView.State != sandbox.StateTerminating {
			t.Fatalf("DELETE while Pod blocked: status=%d view=%+v err=%v", status, delView, err)
		}
		close(release)
		svc.WaitIdle()
		stepAndWait(ctx, svc, 3)

		finalView, _ := svc.Get(ctx, "caller-a", sbx.ID)
		if finalView.State != sandbox.StateTerminated || finalView.ReadyAt != nil || finalView.TerminationReason == nil || *finalView.TerminationReason != sandbox.ReasonCancelledDuringProvisioning {
			t.Fatalf("late Pod not cleanly converged: %+v", finalView)
		}
		rt.mu.Lock()
		if len(rt.secrets) != 0 || len(rt.pods) != 0 {
			t.Fatalf("resources not cleaned: secrets=%d pods=%d", len(rt.secrets), len(rt.pods))
		}
		rt.mu.Unlock()
	})

	t.Run("crash before UID writeback, unknown 404 unresolved, foreign/substitute safety, cleanup order, retention", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, func(o *testOptions) {
			o.GlobalMaxActive = 1
			o.Callers = []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 1, MaxQueued: 4}}
		})

		// Simulate CreatePod returning OutcomeUnknown (e.g. crash/timeout before UID writeback) AND Pod is 404 for N polls!
		var capturedCreationID string
		rt.mu.Lock()
		rt.onCreatePod = func(_ context.Context, spec sandbox.PodSpec) (sandbox.CreateResult, bool) {
			capturedCreationID = spec.CreationID
			rt.mu.Lock()
			rt.podCreates++
			rt.mu.Unlock()
			return sandbox.CreateResult{Name: "sbx-" + spec.SandboxID, Outcome: sandbox.OpUnknown, Err: errors.New("timeout")}, true
		}
		rt.mu.Unlock()

		s1, _, err := svc.Create(ctx, "caller-a", "k-unknown", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 1)

		// Queue a second sandbox s2: must NOT dequeue while s1 is unresolved!
		s2, _, err := svc.Create(ctx, "caller-a", "k-waiting", sandbox.CreateRequest{Template: "ubuntu-node-offline", QueueTimeoutSeconds: intPtr(600)})
		if err != nil {
			t.Fatal(err)
		}

		// Caller cancels s1 -> enters terminating with pod_op=unknown, pod_uid="".
		firstDel, firstStatus, err := svc.Delete(ctx, "caller-a", s1.ID)
		if err != nil || firstStatus != http.StatusAccepted || firstDel.CancelRequestedAt == nil {
			t.Fatalf("first DELETE failed: status=%d view=%+v err=%v", firstStatus, firstDel, err)
		}
		origCancelAt := *firstDel.CancelRequestedAt

		// Repeatedly retry DELETE every 10s (< 30s unresolvedWindow) across 40s total elapsed time:
		// repeated DELETE must stay read-only (202, same cancelRequestedAt) and MUST NOT reset
		// updated_at or prevent unresolved_since from surfacing once the window elapses!
		for range 4 {
			clock.Advance(10 * time.Second)
			retryDel, retryStatus, err := svc.Delete(ctx, "caller-a", s1.ID)
			if err != nil || retryStatus != http.StatusAccepted || retryDel.CancelRequestedAt == nil || *retryDel.CancelRequestedAt != origCancelAt {
				t.Fatalf("repeated DELETE failed or mutated cancelRequestedAt: status=%d view=%+v err=%v", retryStatus, retryDel, err)
			}
			stepAndWait(ctx, svc, 1)
		}
		for range 3 {
			clock.Advance(35 * time.Second)
			stepAndWait(ctx, svc, 1)
		}
		if rt.podCreates != 1 {
			t.Fatalf("unknown Pod was rebuilt! podCreates=%d", rt.podCreates)
		}
		if v, _ := svc.Get(ctx, "caller-a", s1.ID); v.State != sandbox.StateTerminating {
			t.Fatalf("unknown 404 must NOT finalize early: %+v", v)
		}
		if v2, _ := svc.Get(ctx, "caller-a", s2.ID); v2.State != sandbox.StateQueued {
			t.Fatalf("active slot was released while s1 unresolved! s2=%+v", v2)
		}
		unresolvedRow, err := store.GetSandboxInternal(ctx, s1.ID)
		if err != nil || unresolvedRow.UnresolvedSince == "" || unresolvedRow.UnresolvedDetail == "" {
			t.Fatalf("expected s1 flagged unresolved, got %+v err=%v", unresolvedRow, err)
		}
		// Secret MUST NOT be deleted before Pod is resolved and confirmed gone!
		if rt.secretDeletes != 0 {
			t.Fatalf("Secret deleted before Pod resolved: %d", rt.secretDeletes)
		}

		// Retention sweep MUST NOT delete unresolved terminating record even after >24h!
		if purged, err := store.PurgeExpiredSandboxes(ctx, clock.Now().Add(48*time.Hour)); err != nil || purged != 0 {
			t.Fatalf("retention purged uncleaned sandbox: purged=%d err=%v", purged, err)
		}

		// Now late Pod finally appears with matching CreationID, AND DeletePod initially leaves Pod Deleting=true (accepted, not gone)!
		rt.mu.Lock()
		rt.pods[s1.ID] = sandbox.ObservedPod{
			Exists: true, Name: "sbx-" + s1.ID, UID: "pod-late-claimed",
			IP: "10.244.0.99", Phase: sandbox.PodPhaseRunning, Owned: true, CreationID: capturedCreationID,
		}
		rt.onDeletePod = func(_ context.Context, sandboxID, expectedUID string) (sandbox.DeleteResult, bool) {
			rt.mu.Lock()
			defer rt.mu.Unlock()
			rt.podDeletes++
			p := rt.pods[sandboxID]
			p.Deleting = true
			rt.pods[sandboxID] = p
			return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: false}, true
		}
		rt.mu.Unlock()

		// First cleanup pass: claims UID and issues DeletePod, but Pod is still Deleting -> Secret MUST NOT be deleted yet!
		clock.Advance(35 * time.Second)
		stepAndWait(ctx, svc, 1)
		if rt.secretDeletes != 0 {
			t.Fatalf("Secret deleted while Pod still terminating/present! secretDeletes=%d", rt.secretDeletes)
		}

		stops := len(rt.stopCalls)
		clock.Advance(31 * time.Second)
		stepAndWait(ctx, svc, 1)
		stuck, err := store.GetSandboxInternal(ctx, s1.ID)
		if err != nil || stuck.UnresolvedSince == "" || rt.podDeletes != 1 || len(rt.stopCalls) != stops || rt.secretDeletes != 0 {
			t.Fatalf("deleting Pod must only be observed: %+v err=%v deletes=%d stops=%d", stuck, err, rt.podDeletes, len(rt.stopCalls))
		}

		// Kubernetes completes deletion independently. A transient Secret error gets its own window.
		delete(rt.pods, s1.ID)
		rt.onCreatePod = nil
		rt.onDeletePod = nil
		rt.onGetSecret = func(context.Context, string, bool) (sandbox.ObservedSecret, error, bool) {
			return sandbox.ObservedSecret{}, errors.New("temporary Secret read failure"), true
		}
		clock.Advance(30 * time.Second)
		stepAndWait(ctx, svc, 1)
		progress, err := store.GetSandboxInternal(ctx, s1.ID)
		if err != nil || !progress.PodCleaned || progress.SecretCleaned || progress.UnresolvedSince != "" || progress.UnresolvedDetail != "" {
			t.Fatalf("Secret inherited Pod cleanup timeout: %+v err=%v", progress, err)
		}
		rt.onGetSecret = nil
		stepAndWait(ctx, svc, 3)

		s1Final, _ := svc.Get(ctx, "caller-a", s1.ID)
		if s1Final.State != sandbox.StateTerminated || s1Final.RetentionExpiresAt == nil || s1Final.ContentAvailable {
			t.Fatalf("expected s1 finalized with retentionExpiresAt: %+v", s1Final)
		}
		if rt.secretDeletes != 1 {
			t.Fatalf("expected 1 Secret delete after Pod gone, got %d", rt.secretDeletes)
		}
		// s2 should now have claimed the freed active slot and reached ready!
		s2View, _ := svc.Get(ctx, "caller-a", s2.ID)
		if s2View.State != sandbox.StateReady {
			t.Fatalf("s2 should have dequeued into freed slot, got %+v", s2View)
		}

		// Substitute Pod replaces s2's known UID -> NEVER deleted, s2 transitions to pod_lost and cleans Secret only.
		rt.mu.Lock()
		rt.pods[s2.ID] = sandbox.ObservedPod{
			Exists: true, Name: "sbx-" + s2.ID, UID: "substitute-foreign-uid",
			Owned: true, CreationID: "ffffffffffffffffffffffffffffffff",
		}
		rt.mu.Unlock()
		clock.Advance(5 * time.Second)
		stepAndWait(ctx, svc, 3)
		rt.mu.Lock()
		subPod, subStillPresent := rt.pods[s2.ID]
		rt.mu.Unlock()
		if !subStillPresent || subPod.UID != "substitute-foreign-uid" {
			t.Fatalf("substitute Pod was improperly deleted!")
		}
		if v2, _ := svc.Get(ctx, "caller-a", s2.ID); v2.State != sandbox.StateTerminated || *v2.TerminationReason != sandbox.ReasonPodLost {
			t.Fatalf("s2 should terminate with pod_lost after UID substitution: %+v", v2)
		}

		// Retention window: s1 readable before 24h, purged after 24h -> 404.
		clock.Advance(23 * time.Hour)
		stepAndWait(ctx, svc, 1)
		if _, err := svc.GetByCreateKey(ctx, "caller-a", "k-unknown"); err != nil {
			t.Fatalf("s1 should still be readable within 24h retention: %v", err)
		}
		clock.Advance(2 * time.Hour)
		stepAndWait(ctx, svc, 1)
		if _, err := svc.Get(ctx, "caller-a", s1.ID); !errors.Is(err, sandbox.ErrNotFound) {
			t.Fatalf("s1 should be purged after 24h retention, got %v", err)
		}
		if _, err := svc.GetByCreateKey(ctx, "caller-a", "k-unknown"); !errors.Is(err, sandbox.ErrNotFound) {
			t.Fatalf("s1 createKey should be 404 after 24h retention, got %v", err)
		}
	})

	t.Run("AlreadyExists foreign object is never claimed or deleted", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, nil)

		rt.mu.Lock()
		rt.onCreatePod = func(_ context.Context, spec sandbox.PodSpec) (sandbox.CreateResult, bool) {
			rt.mu.Lock()
			defer rt.mu.Unlock()
			// Pre-existing Pod with same name & ownership labels, but DIFFERENT creationID!
			rt.pods[spec.SandboxID] = sandbox.ObservedPod{
				Exists: true, Name: "sbx-" + spec.SandboxID, UID: "foreign-uid-999",
				Owned: true, CreationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			}
			return sandbox.CreateResult{Name: "sbx-" + spec.SandboxID, Outcome: sandbox.OpAlreadyExists, Err: errors.New("already exists")}, true
		}
		rt.mu.Unlock()

		s, _, err := svc.Create(ctx, "caller-a", "k-foreign", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 3)

		v, _ := svc.Get(ctx, "caller-a", s.ID)
		if v.State != sandbox.StateTerminated || v.ReadyAt != nil || *v.TerminationReason != sandbox.ReasonProvisioningFailed {
			t.Fatalf("foreign AlreadyExists should fail provisioning: %+v", v)
		}
		rt.mu.Lock()
		foreignPod, exists := rt.pods[s.ID]
		rt.mu.Unlock()
		if !exists || foreignPod.UID != "foreign-uid-999" {
			t.Fatal("foreign Pod from AlreadyExists was improperly deleted!")
		}
	})
}

func TestTamperedSameUIDPodAndSecretAndDeleteConflictNeverReleaseSlot(t *testing.T) {
	ctx := context.Background()

	t.Run("same-UID Pod lost ownership labels is never treated as gone, Secret preserved, slot held", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, func(o *testOptions) {
			o.GlobalMaxActive = 1
			o.Callers = []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 1, MaxQueued: 4}}
		})

		s1, _, err := svc.Create(ctx, "caller-a", "k-tamper-pod", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 2)
		s2, _, err := svc.Create(ctx, "caller-a", "k-wait-pod", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
		if err != nil {
			t.Fatal(err)
		}

		// Same Pod UID still running, but ownership labels dropped (Owned=false)!
		rt.mu.Lock()
		p := rt.pods[s1.ID]
		origUID := p.UID
		p.Owned = false
		rt.pods[s1.ID] = p
		rt.mu.Unlock()

		_, _, err = svc.Delete(ctx, "caller-a", s1.ID)
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 3)

		row, _ := store.GetSandboxInternal(ctx, s1.ID)
		if row.State != sandbox.StateTerminating || row.PodCleaned || row.SecretCleaned || row.UnresolvedSince == "" {
			t.Fatalf("same-UID unowned Pod must stay terminating+unresolved without marking cleaned: %+v", row)
		}
		if rt.podDeletes != 0 || rt.secretDeletes != 0 {
			t.Fatalf("must not delete tampered same-UID Pod or its Secret: podDel=%d secDel=%d", rt.podDeletes, rt.secretDeletes)
		}
		if v2, _ := svc.Get(ctx, "caller-a", s2.ID); v2.State != sandbox.StateQueued {
			t.Fatalf("active slot must NOT be released while same-UID Pod is still alive: s2=%+v", v2)
		}
		rt.mu.Lock()
		if cur, ok := rt.pods[s1.ID]; !ok || cur.UID != origUID {
			t.Fatal("same-UID Pod disappeared unexpectedly")
		}
		rt.mu.Unlock()
	})

	t.Run("same-UID Secret altered creation-id is never deleted or finalized", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, func(o *testOptions) {
			o.GlobalMaxActive = 1
			o.Callers = []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 1, MaxQueued: 4}}
		})

		s1, _, err := svc.Create(ctx, "caller-a", "k-tamper-sec", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 2)
		s2, _, err := svc.Create(ctx, "caller-a", "k-wait-sec", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
		if err != nil {
			t.Fatal(err)
		}

		// Tamper Secret creation-id while keeping the same Secret UID!
		rt.mu.Lock()
		sec := rt.secrets[s1.ID]
		origSecUID := sec.UID
		sec.CreationID = "deadbeefdeadbeefdeadbeefdeadbeef"
		rt.secrets[s1.ID] = sec
		rt.mu.Unlock()

		_, _, err = svc.Delete(ctx, "caller-a", s1.ID)
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 3)

		row, _ := store.GetSandboxInternal(ctx, s1.ID)
		if row.State != sandbox.StateTerminating || !row.PodCleaned || row.SecretCleaned || row.UnresolvedSince == "" {
			t.Fatalf("same-UID tampered Secret must stay terminating+unresolved after Pod cleaned: %+v", row)
		}
		if rt.secretDeletes != 0 {
			t.Fatalf("must not delete tampered Secret: secretDeletes=%d", rt.secretDeletes)
		}
		if v2, _ := svc.Get(ctx, "caller-a", s2.ID); v2.State != sandbox.StateQueued {
			t.Fatalf("active slot must NOT be released while same-UID Secret is unresolved: s2=%+v", v2)
		}
		rt.mu.Lock()
		if cur, ok := rt.secrets[s1.ID]; !ok || cur.UID != origSecUID {
			t.Fatal("same-UID Secret disappeared unexpectedly")
		}
		rt.mu.Unlock()
	})

	t.Run("DELETE 409 conflict while original Pod still exists re-observes and does not release slot", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, nil)

		s1, _, err := svc.Create(ctx, "caller-a", "k-del-conflict", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 2)

		// Inject DeletePod returning UIDMismatch (409 conflict) while Pod still exists with same UID!
		rt.mu.Lock()
		rt.onDeletePod = func(context.Context, string, string) (sandbox.DeleteResult, bool) {
			return sandbox.DeleteResult{Outcome: sandbox.OpRejected, UIDMismatch: true, Err: errors.New("409 conflict")}, true
		}
		rt.mu.Unlock()

		_, _, _ = svc.Delete(ctx, "caller-a", s1.ID)
		clock.Advance(40 * time.Second)
		stepAndWait(ctx, svc, 2)

		row, _ := store.GetSandboxInternal(ctx, s1.ID)
		if row.State != sandbox.StateTerminating || row.PodCleaned || rt.secretDeletes != 0 || row.UnresolvedSince == "" {
			t.Fatalf("DELETE conflict with live Pod must NOT mark cleaned or delete Secret: row=%+v secDel=%d", row, rt.secretDeletes)
		}
	})

	t.Run("persistent Get error and stuck finalizer enter unresolved and throttle polling", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, nil)

		s1, _, err := svc.Create(ctx, "caller-a", "k-get-err", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 2)
		_, _, _ = svc.Delete(ctx, "caller-a", s1.ID)

		var getCalls atomic.Int32
		rt.mu.Lock()
		rt.onGetPod = func(_ context.Context, _ string, forCleanup bool) (sandbox.ObservedPod, error, bool) {
			if forCleanup {
				getCalls.Add(1)
				return sandbox.ObservedPod{}, errors.New("apiserver 503"), true
			}
			return sandbox.ObservedPod{}, nil, false
		}
		rt.mu.Unlock()

		clock.Advance(40 * time.Second)
		stepAndWait(ctx, svc, 1)
		row, _ := store.GetSandboxInternal(ctx, s1.ID)
		if row.UnresolvedSince == "" {
			t.Fatalf("persistent cleanup Get error should mark unresolved after window: %+v", row)
		}
		// Immediate subsequent ticks within UnresolvedPollInterval (30s) must be throttled!
		before := getCalls.Load()
		clock.Advance(5 * time.Second)
		stepAndWait(ctx, svc, 3)
		if getCalls.Load() != before {
			t.Fatalf("unresolved row was not throttled: calls went from %d to %d", before, getCalls.Load())
		}
	})
}

func TestProvisioningRecoverySecretVerificationAndKubeletAttribution(t *testing.T) {
	ctx := context.Background()

	t.Run("Secret succeeded before crash, then replaced -> must NOT create Pod mounting substitute Secret", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		rt := newFakeRuntime(clock)
		svc1 := newTestService(t, store, rt, clock, nil)

		// Pause right after Secret creation by injecting a cancelled context on CreatePod or blocking CreatePod?
		// Even simpler: manually drive Secret creation via a runtime hook that blocks Pod creation by cancelling ctx!
		s1, _, err := svc1.Create(ctx, "caller-a", "k-sec-replaced", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
		if err != nil {
			t.Fatal(err)
		}
		// Claim and create Secret only, simulating crash before BeginPodCreate:
		claimCtx := ctx
		claimed, err := store.ClaimNextQueuedSandbox(claimCtx, clock.Now(), 4, func(sandbox.CallerPolicy, string) sandbox.DequeueDecision {
			return sandbox.DequeueDecision{Authorized: true, MaxActive: 2}
		})
		if err != nil || !claimed {
			t.Fatalf("claim: %v %v", claimed, err)
		}
		rec, _ := store.GetSandboxInternal(ctx, s1.ID)
		if ok, err := store.BeginSecretCreate(ctx, s1.ID, clock.Now()); err != nil || !ok {
			t.Fatalf("BeginSecretCreate: %v %v", ok, err)
		}
		secRes := rt.CreateSecret(ctx, s1.ID, rec.CreationID, clock.Now().Add(30*time.Minute), "")
		if err := store.RecordSecretOutcome(ctx, s1.ID, sandbox.OpSucceeded, secRes.UID, false, clock.Now()); err != nil {
			t.Fatal(err)
		}

		// Replace Secret in cluster with a substitute UID before CP restarts!
		rt.mu.Lock()
		rt.secrets[s1.ID] = sandbox.ObservedSecret{
			Exists: true, Name: "sbx-" + s1.ID + "-tls", UID: "substitute-secret-uid",
			Owned: true, CreationID: "00000000000000000000000000000000",
		}
		rt.mu.Unlock()

		// Restart CP: MUST verify original Secret UID/creationID before creating Pod -> refuses to create Pod and leaves substitute Secret untouched!
		svc2 := newTestService(t, store, rt, clock, nil)
		stepAndWait(ctx, svc2, 3)

		if rt.podCreates != 0 {
			t.Fatalf("Pod was created against a substitute Secret! podCreates=%d", rt.podCreates)
		}
		finalView, _ := svc2.Get(ctx, "caller-a", s1.ID)
		if finalView.State != sandbox.StateTerminated || finalView.TerminationReason == nil || *finalView.TerminationReason != sandbox.ReasonProvisioningFailed {
			t.Fatalf("expected terminated(provisioning_failed), got %+v", finalView)
		}
		rt.mu.Lock()
		if sec, ok := rt.secrets[s1.ID]; !ok || sec.UID != "substitute-secret-uid" {
			t.Fatal("substitute Secret was improperly deleted!")
		}
		rt.mu.Unlock()
	})

	t.Run("Provisioning restart past deadline checks existing kubelet OOMKilled before wall clock", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		rt := newFakeRuntime(clock)
		svc1 := newTestService(t, store, rt, clock, nil)

		// Create Pod in Pending initially so sandbox stays in provisioning with known Pod UID.
		rt.mu.Lock()
		rt.onCreatePod = func(_ context.Context, spec sandbox.PodSpec) (sandbox.CreateResult, bool) {
			rt.mu.Lock()
			defer rt.mu.Unlock()
			rt.podCreates++
			uid := "pod-prov-oom"
			rt.pods[spec.SandboxID] = sandbox.ObservedPod{
				Exists: true, Name: "sbx-" + spec.SandboxID, UID: uid,
				Phase: sandbox.PodPhasePending, Owned: true, CreationID: spec.CreationID,
			}
			return sandbox.CreateResult{Name: "sbx-" + spec.SandboxID, UID: uid, Outcome: sandbox.OpSucceeded}, true
		}
		rt.mu.Unlock()

		s1, _, err := svc1.Create(ctx, "caller-a", "k-prov-oom", sandbox.CreateRequest{
			Template:                   "ubuntu-node-offline",
			ProvisioningTimeoutSeconds: intPtr(30),
			TTLSeconds:                 intPtr(60),
		})
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc1, 1)
		if v, _ := svc1.Get(ctx, "caller-a", s1.ID); v.State != sandbox.StateProvisioning {
			t.Fatalf("expected provisioning, got %+v", v)
		}

		// While CP is offline, Pod OOMKills at +10s; CP restarts at +120s (past BOTH provDeadline and deadlineAt)!
		oomAt := clock.Now().Add(10 * time.Second)
		rt.mu.Lock()
		p := rt.pods[s1.ID]
		p.Phase = sandbox.PodPhaseFailed
		p.ContainerTerminated = true
		p.TerminationReason = "OOMKilled"
		p.ExitCode = 137
		p.FinishedAt = oomAt
		rt.pods[s1.ID] = p
		rt.mu.Unlock()

		clock.Advance(120 * time.Second)
		svc2 := newTestService(t, store, rt, clock, nil)
		stepAndWait(ctx, svc2, 3)

		finalView, _ := svc2.Get(ctx, "caller-a", s1.ID)
		if finalView.State != sandbox.StateTerminated || finalView.TerminationReason == nil || *finalView.TerminationReason != sandbox.ReasonOOMKilled {
			t.Fatalf("provisioning restart must preserve kubelet OOMKilled over wall clock: %+v", finalView)
		}
	})

	t.Run("Persistent Pod Get errors past deadline transition provisioning and ready to terminating unresolved without releasing slot", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, func(o *testOptions) {
			o.GlobalMaxActive = 2
			o.Callers = []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 4}}
		})

		// 1. Provisioning Pod in Pending, then K8s GetPod starts failing persistently past provDeadlineAt.
		rt.mu.Lock()
		rt.onCreatePod = func(_ context.Context, spec sandbox.PodSpec) (sandbox.CreateResult, bool) {
			rt.mu.Lock()
			defer rt.mu.Unlock()
			rt.podCreates++
			uid := "pod-prov-err"
			rt.pods[spec.SandboxID] = sandbox.ObservedPod{
				Exists: true, Name: "sbx-" + spec.SandboxID, UID: uid,
				Phase: sandbox.PodPhasePending, Owned: true, CreationID: spec.CreationID,
			}
			return sandbox.CreateResult{Name: "sbx-" + spec.SandboxID, UID: uid, Outcome: sandbox.OpSucceeded}, true
		}
		rt.mu.Unlock()
		provSbx, _, err := svc.Create(ctx, "caller-a", "k-prov-get-err", sandbox.CreateRequest{
			Template:                   "ubuntu-node-offline",
			ProvisioningTimeoutSeconds: intPtr(30),
			TTLSeconds:                 intPtr(300),
		})
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 1)

		// 2. Ready sandbox whose K8s GetPod will also fail persistently past deadlineAt.
		rt.mu.Lock()
		rt.onCreatePod = nil
		rt.mu.Unlock()
		readySbx, _, err := svc.Create(ctx, "caller-a", "k-ready-get-err", sandbox.CreateRequest{
			Template:   "ubuntu-node-offline",
			TTLSeconds: intPtr(60),
		})
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 2)
		if v, _ := svc.Get(ctx, "caller-a", readySbx.ID); v.State != sandbox.StateReady {
			t.Fatalf("expected readySbx ready, got %+v", v)
		}

		// Queue a 3rd sandbox to verify neither erroring sandbox releases its active slot!
		waitingSbx, _, err := svc.Create(ctx, "caller-a", "k-wait-err", sandbox.CreateRequest{
			Template:            "ubuntu-node-offline",
			QueueTimeoutSeconds: intPtr(600),
		})
		if err != nil {
			t.Fatal(err)
		}

		// Now inject persistent K8s GetPod errors for BOTH normal and cleanup reads!
		rt.mu.Lock()
		rt.onGetPod = func(context.Context, string, bool) (sandbox.ObservedPod, error, bool) {
			return sandbox.ObservedPod{}, errors.New("apiserver unavailable"), true
		}
		rt.mu.Unlock()

		// Advance past provSbx's provisioningTimeout (30s), still before readySbx's deadline (60s):
		// While Pod cannot be observed, transition immediately to terminating with NULL reason (no premature wall-clock freeze).
		clock.Advance(35 * time.Second)
		stepAndWait(ctx, svc, 1)
		provRow, _ := store.GetSandboxInternal(ctx, provSbx.ID)
		if provRow.State != sandbox.StateTerminating || provRow.TerminationReason != "" || provRow.PodCleaned {
			t.Fatalf("provisioning GetPod error past provDeadline must fence into terminating with unset reason and podCleaned=false: %+v", provRow)
		}
		if v, _ := svc.Get(ctx, "caller-a", readySbx.ID); v.State != sandbox.StateReady {
			t.Fatalf("readySbx before deadline must stay ready on K8s error: %+v", v)
		}

		// Advance past readySbx's deadlineAt (60s) while readySbx's Pod actually OOMKilled earlier (at +20s)!
		oomTime := clock.Now().Add(-15 * time.Second) // 20s after start, well before deadlineAt=60s
		rt.mu.Lock()
		rp := rt.pods[readySbx.ID]
		rp.Phase = sandbox.PodPhaseFailed
		rp.ContainerTerminated = true
		rp.TerminationReason = "OOMKilled"
		rp.ExitCode = 137
		rp.FinishedAt = oomTime
		rt.pods[readySbx.ID] = rp
		rt.mu.Unlock()

		clock.Advance(40 * time.Second)
		stepAndWait(ctx, svc, 1)
		readyRow, _ := store.GetSandboxInternal(ctx, readySbx.ID)
		if readyRow.State != sandbox.StateTerminating || readyRow.TerminationReason != "" || readyRow.PodCleaned {
			t.Fatalf("ready GetPod error past deadlineAt must fence into terminating with unset reason and podCleaned=false: %+v", readyRow)
		}
		clock.Advance(35 * time.Second)
		stepAndWait(ctx, svc, 1)
		provRow, _ = store.GetSandboxInternal(ctx, provSbx.ID)
		readyRow, _ = store.GetSandboxInternal(ctx, readySbx.ID)
		if provRow.UnresolvedSince == "" || readyRow.UnresolvedSince == "" {
			t.Fatalf("persistent cleanup GetPod errors must mark both unresolved: prov=%q ready=%q", provRow.UnresolvedSince, readyRow.UnresolvedSince)
		}
		if v, _ := svc.Get(ctx, "caller-a", waitingSbx.ID); v.State != sandbox.StateQueued {
			t.Fatalf("active slots must stay held while cleanup errors are unresolved: waiting=%+v", v)
		}

		// Now K8s recovers! Cleanup reads the original Pods BEFORE deleting them:
		// - readySbx MUST preserve earlier kubelet OOMKilled (NOT wall-clock deadline_exceeded)!
		// - provSbx (still Pending, 145s < 300s deadlineAt) MUST preserve provisioning_timeout!
		rt.mu.Lock()
		rt.onGetPod = nil
		rt.onDeletePod = func(_ context.Context, id, _ string) (sandbox.DeleteResult, bool) {
			if id != readySbx.ID {
				return sandbox.DeleteResult{}, false
			}
			return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded}, true
		}
		rt.mu.Unlock()
		clock.Advance(35 * time.Second)
		stepAndWait(ctx, svc, 1)
		pending, err := store.GetSandboxInternal(ctx, readySbx.ID)
		if err != nil || pending.TerminationReason != sandbox.ReasonOOMKilled || pending.PodCleaned || pending.UnresolvedSince != "" || pending.UnresolvedDetail != "" {
			t.Fatalf("async delete inherited attribution failure: %+v err=%v", pending, err)
		}
		delete(rt.pods, readySbx.ID)
		stepAndWait(ctx, svc, 3)

		readyDone, _ := svc.Get(ctx, "caller-a", readySbx.ID)
		if readyDone.State != sandbox.StateTerminated || readyDone.TerminationReason == nil || *readyDone.TerminationReason != sandbox.ReasonOOMKilled {
			t.Fatalf("after GetPod recovery, earlier OOMKilled must win over wall-clock deadline: %+v", readyDone)
		}
		provDone, _ := svc.Get(ctx, "caller-a", provSbx.ID)
		if provDone.State != sandbox.StateTerminated || provDone.TerminationReason == nil || *provDone.TerminationReason != sandbox.ReasonProvisioningTimeout {
			t.Fatalf("after GetPod recovery before deadlineAt, pending Pod must attribute provisioning_timeout: %+v", provDone)
		}
		if v, _ := svc.Get(ctx, "caller-a", waitingSbx.ID); v.State != sandbox.StateReady {
			t.Fatalf("waitingSbx should dequeue after cleanup completes: %+v", v)
		}
	})
}
