package k8s

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
	"github.com/lorelum/agent-platform/internal/sandboxdaemon"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestSandboxRuntimeLifecycleWithRealDaemonAndClientGoFake(t *testing.T) {
	ctx := context.Background()
	caSec, clientSec := makeSandboxTrustSecrets(t, "agent-platform", false)
	fakeCS := fake.NewSimpleClientset(caSec, clientSec)

	var (
		mu            sync.Mutex
		daemonSrv     *sandboxdaemon.Server
		daemonStarted bool
		adapter       *SandboxAdapter
		createdPodUID string
		createdSecUID string
		createdSec    *corev1.Secret
	)
	defer func() {
		mu.Lock()
		srv := daemonSrv
		mu.Unlock()
		if srv != nil {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.HTTPServer().Shutdown(shutCtx)
		}
	}()

	fakeCS.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		s := a.(k8stesting.CreateAction).GetObject().(*corev1.Secret)
		if s.Namespace == "ap-sandbox" {
			s.UID = types.UID("sec-uid-real-1")
			mu.Lock()
			createdSecUID = string(s.UID)
			createdSec = s.DeepCopy()
			mu.Unlock()
		}
		return false, nil, nil
	})
	fakeCS.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		if p.Namespace != "ap-sandbox" {
			return false, nil, nil
		}
		p.UID = types.UID(testPodUID)
		p.Status.Phase = corev1.PodRunning
		p.Status.PodIP = "127.0.0.1"
		mu.Lock()
		createdPodUID = string(p.UID)
		sec := createdSec
		mu.Unlock()

		// Spin up a real sandboxdaemon using the instance TLS Secret written by CP!
		sandboxID := p.Labels[LabelSandboxID]
		if sec == nil {
			t.Errorf("sandbox Secret was not created before Pod")
			return false, nil, nil
		}
		if sec.Labels[LabelSandboxCreationID] == "" || sec.Labels[LabelSandboxCreationID] != p.Labels[LabelSandboxCreationID] {
			t.Errorf("creation-id label mismatch between Secret (%q) and Pod (%q)", sec.Labels[LabelSandboxCreationID], p.Labels[LabelSandboxCreationID])
		}
		var deadlineStr string
		for _, env := range p.Spec.Containers[0].Env {
			if env.Name == daemonv1.EnvDeadlineAt {
				deadlineStr = env.Value
			}
		}
		deadlineAt, err := time.Parse(time.RFC3339, deadlineStr)
		if err != nil {
			t.Errorf("parse Pod deadline env %q: %v", deadlineStr, err)
			return false, nil, nil
		}

		tlsDir := t.TempDir()
		for k, v := range sec.Data {
			if err := os.WriteFile(filepath.Join(tlsDir, k), v, 0o600); err != nil {
				t.Errorf("write tls file: %v", err)
				return false, nil, nil
			}
		}
		workRoot := filepath.Join(t.TempDir(), "work")
		stateDir := filepath.Join(t.TempDir(), "state")
		_ = os.MkdirAll(workRoot, 0o750)
		_ = os.MkdirAll(stateDir, 0o750)
		layout := sandboxdaemon.NewLayout(workRoot, stateDir)
		if err := layout.CheckStartup(); err != nil {
			t.Errorf("daemon layout CheckStartup: %v", err)
			return false, nil, nil
		}
		sm, err := sandboxdaemon.NewStateMachine(sandboxdaemon.StateConfig{
			SandboxID:   sandboxID,
			PodUID:      testPodUID,
			WorkRoot:    daemonv1.MountWorkRoot,
			DeadlineAt:  deadlineAt,
			IdleTimeout: 300 * time.Second,
		})
		if err != nil {
			t.Errorf("daemon state machine: %v", err)
			return false, nil, nil
		}
		srv, err := sandboxdaemon.NewServer(sandboxdaemon.ServerConfig{
			ListenAddr: "127.0.0.1:0",
			TLSDir:     tlsDir,
			State:      sm,
			Layout:     layout,
		})
		if err != nil {
			t.Errorf("daemon server: %v", err)
			return false, nil, nil
		}
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Errorf("daemon listen: %v", err)
			return false, nil, nil
		}
		_, portStr, _ := net.SplitHostPort(rawLn.Addr().String())
		port, _ := strconv.Atoi(portStr)
		mu.Lock()
		adapter.daemonPortOverride = port
		daemonSrv = srv
		daemonStarted = true
		mu.Unlock()
		tlsLn := tls.NewListener(rawLn, srv.HTTPServer().TLSConfig)
		go func() { _ = srv.HTTPServer().Serve(tlsLn) }()
		return false, nil, nil
	})

	var err error
	adapter, err = newSandboxAdapter(fakeCS, fakeCS, "agent-platform", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.ConfigureSandboxTLS(ctx, SandboxTLSRefs{
		ServerCASecret: DefaultSandboxServerCASecret,
		ClientSecret:   DefaultSandboxClientSecret,
	}); err != nil {
		t.Fatal(err)
	}
	store, _ := sqlitetest.New(t)
	svc, err := sandbox.New(store, adapter, sandbox.Options{
		GlobalMaxActive: 2,
		GlobalMaxQueued: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutDaemon(ctx, testDaemonImg, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateManagedTemplate(ctx, sandbox.ManagedTemplate{
		Name:            "ubuntu-node-offline",
		Platform:        sandbox.PlatformLinuxAMD64,
		ImageDigest:     testTemplateImg,
		UID:             1000,
		GID:             1000,
		DefaultWorkdir:  "/work/workspace",
		DefaultNetwork:  sandbox.NetworkNone,
		ResourceProfile: sandbox.ResourceProfileStandard,
		DefaultEnv:      map[string]string{"LANG": "C.UTF-8"},
		Enabled:         true,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.CreateCaller(ctx, sandbox.CallerPolicy{CallerID: "caller-a", MaxActive: 2, MaxQueued: 4}); err != nil {
		t.Fatal(err)
	}
	// Create -> dequeue -> Secret+Pod -> real mTLS VerifyReady -> ready!
	created, isNew, err := svc.Create(ctx, "caller-a", "k8s-fake-e2e", sandbox.CreateRequest{Template: "ubuntu-node-offline"})
	if err != nil || !isNew {
		t.Fatalf("create: isNew=%v err=%v", isNew, err)
	}
	svc.Step(ctx)
	svc.WaitIdle()
	svc.Step(ctx)
	svc.WaitIdle()

	readyView, err := svc.Get(ctx, "caller-a", created.ID)
	if err != nil || readyView.State != sandbox.StateReady || readyView.PodUID == nil || *readyView.PodUID != testPodUID || !readyView.ContentAvailable {
		t.Fatalf("expected ready through real mTLS daemon, got %+v err=%v (daemonStarted=%v)", readyView, err, daemonStarted)
	}
	if createdSecUID == "" || createdPodUID != testPodUID {
		t.Fatalf("unexpected UIDs: secret=%q pod=%q", createdSecUID, createdPodUID)
	}

	// Verify sandbox.ObservedPod and sandbox.ObservedSecret carry persisted CreationID.
	obsPod, err := adapter.GetPod(ctx, created.ID)
	if err != nil || !obsPod.Exists || !obsPod.Owned || obsPod.CreationID == "" {
		t.Fatalf("observed Pod missing creationId: %+v err=%v", obsPod, err)
	}
	obsSec, err := adapter.GetSecret(ctx, created.ID)
	if err != nil || !obsSec.Exists || !obsSec.Owned || obsSec.CreationID != obsPod.CreationID {
		t.Fatalf("observed Secret creationId mismatch: %+v err=%v", obsSec, err)
	}

	// DELETE -> best-effort stop + UID-preconditioned Pod delete -> Secret delete -> terminated!
	delView, status, err := svc.Delete(ctx, "caller-a", created.ID)
	if err != nil || status != http.StatusAccepted || delView.State != sandbox.StateTerminating {
		t.Fatalf("DELETE ready: status=%d view=%+v err=%v", status, delView, err)
	}
	svc.Step(ctx)
	svc.WaitIdle()
	svc.Step(ctx)
	svc.WaitIdle()

	finalView, err := svc.Get(ctx, "caller-a", created.ID)
	if err != nil || finalView.State != sandbox.StateTerminated || finalView.TerminationReason == nil || *finalView.TerminationReason != sandbox.ReasonDeletedByCaller || finalView.ContentAvailable {
		t.Fatalf("expected terminated(deleted_by_caller), got %+v err=%v", finalView, err)
	}
	if _, err := fakeCS.CoreV1().Pods("ap-sandbox").Get(ctx, SandboxPodName(created.ID), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("Pod still present after cleanup: err=%v", err)
	}
	if _, err := fakeCS.CoreV1().Secrets("ap-sandbox").Get(ctx, SandboxSecretName(created.ID), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("Secret still present after cleanup: err=%v", err)
	}
}
