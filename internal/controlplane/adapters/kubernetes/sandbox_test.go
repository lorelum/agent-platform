package k8s

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/sandboxdaemon"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testSandboxID   = "11111111-1111-4111-8111-111111111111"
	testSandboxID2  = "44444444-4444-4444-8444-444444444444"
	testPodUID      = "22222222-2222-4222-8222-222222222222"
	testOtherPodUID = "99999999-9999-4999-8999-999999999999"
	testTemplateImg = "registry.example.internal/sandbox/ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	testDaemonImg   = "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

func validTestSandboxSpec(now time.Time) SandboxPodSpec {
	return SandboxPodSpec{
		SandboxID:               testSandboxID,
		TemplateImage:           testTemplateImg,
		DaemonImage:             testDaemonImg,
		UID:                     1000,
		GID:                     1000,
		DeadlineAt:              now.Add(30 * time.Minute),
		IdleTimeoutSeconds:      300,
		CPURequest:              resource.MustParse("500m"),
		CPULimit:                resource.MustParse("2"),
		MemoryRequest:           resource.MustParse("1Gi"),
		MemoryLimit:             resource.MustParse("4Gi"),
		EphemeralStorageRequest: resource.MustParse("1Gi"),
		EphemeralStorageLimit:   resource.MustParse("4Gi"),
		WorkVolumeSizeLimit:     resource.MustParse("4Gi"),
		DaemonStateSizeLimit:    resource.MustParse("256Mi"),
		TemplateEnv:             map[string]string{"LANG": "C.UTF-8"},
	}
}

func makeSandboxTrustSecrets(t *testing.T, cpNamespace string, sharedCA bool) (*corev1.Secret, *corev1.Secret) {
	t.Helper()
	now := time.Now().UTC()
	genCA := func(serial int64) (*x509.Certificate, *ecdsa.PrivateKey, []byte, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(72 * time.Hour),
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		privDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})
	}

	sCA, sKey, sCertPEM, sKeyPEM := genCA(1)
	cCA, cKey, cCertPEM := sCA, sKey, sCertPEM
	if !sharedCA {
		cCA, cKey, cCertPEM, _ = genCA(2)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(daemonv1.CPClientSPIFFE)
	leafTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(3),
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(24 * time.Hour),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs:                  []*url.URL{u},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, cCA, leafKey.Public(), cKey)
	if err != nil {
		t.Fatal(err)
	}
	leafPrivDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}

	caSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: DefaultSandboxServerCASecret, Namespace: cpNamespace},
		Data: map[string][]byte{
			corev1.TLSCertKey:       sCertPEM,
			corev1.TLSPrivateKeyKey: sKeyPEM,
		},
	}
	clientSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: DefaultSandboxClientSecret, Namespace: cpNamespace},
		Data: map[string][]byte{
			"ca.crt":                cCertPEM,
			corev1.TLSCertKey:       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
			corev1.TLSPrivateKeyKey: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: leafPrivDER}),
		},
	}
	return caSec, clientSec
}

func TestRenderSandboxPodSecurityAndLayoutBaseline(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	spec := validTestSandboxSpec(now)
	pod, err := RenderSandboxPod("ap-sandbox", spec, now)
	if err != nil {
		t.Fatalf("RenderSandboxPod: %v", err)
	}

	if pod.Name != "sbx-"+testSandboxID || pod.Namespace != "ap-sandbox" {
		t.Fatalf("unexpected pod meta: %s/%s", pod.Namespace, pod.Name)
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatalf("RestartPolicy=%s, want Never", pod.Spec.RestartPolicy)
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatal("AutomountServiceAccountToken must be false")
	}
	if pod.Spec.EnableServiceLinks == nil || *pod.Spec.EnableServiceLinks {
		t.Fatal("EnableServiceLinks must be false")
	}
	if len(pod.Spec.InitContainers) != 0 {
		t.Fatalf("single ImageVolume layout must not add initContainers, got %d", len(pod.Spec.InitContainers))
	}
	if pod.Spec.SecurityContext == nil || *pod.Spec.SecurityContext.FSGroup != 1000 || !*pod.Spec.SecurityContext.RunAsNonRoot {
		t.Fatalf("invalid pod securityContext: %+v", pod.Spec.SecurityContext)
	}
	if *pod.Spec.ActiveDeadlineSeconds != 1860 {
		t.Fatalf("ActiveDeadlineSeconds=%d, want 1860", *pod.Spec.ActiveDeadlineSeconds)
	}
	c := pod.Spec.Containers[0]
	if len(c.Command) != 1 || c.Command[0] != daemonv1.DaemonBinaryPath {
		t.Fatalf("command=%v, want [%s]", c.Command, daemonv1.DaemonBinaryPath)
	}
	if c.WorkingDir != daemonv1.MountWorkRoot {
		t.Fatalf("workingDir=%q, want %q", c.WorkingDir, daemonv1.MountWorkRoot)
	}
	if c.SecurityContext == nil || !*c.SecurityContext.ReadOnlyRootFilesystem || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Fatalf("invalid container securityContext: %+v", c.SecurityContext)
	}

	// Verify ImageVolume and Secret 0440 mode.
	var foundImgVol, foundTLSVol bool
	for _, v := range pod.Spec.Volumes {
		if v.Name == "daemon-bin" && v.Image != nil && v.Image.Reference == testDaemonImg {
			foundImgVol = true
		}
		if v.Name == "tls" && v.Secret != nil && v.Secret.SecretName == SandboxSecretName(testSandboxID) && v.Secret.DefaultMode != nil && *v.Secret.DefaultMode == 0440 {
			foundTLSVol = true
		}
	}
	if !foundImgVol || !foundTLSVol {
		t.Fatalf("missing expected volumes: image=%v tls0440=%v", foundImgVol, foundTLSVol)
	}

	// Untrusted template env must not override AP_* or HOME/TMPDIR.
	badEnv := validTestSandboxSpec(now)
	badEnv.TemplateEnv = map[string]string{"AP_DAEMON_SANDBOX_ID": "spoofed"}
	if _, err := RenderSandboxPod("ap-sandbox", badEnv, now); err == nil {
		t.Fatal("expected reserved AP_* template env to be rejected")
	}

	// Floating image tag must be rejected.
	badTag := validTestSandboxSpec(now)
	badTag.TemplateImage = "registry.example.internal/sandbox/ubuntu:latest"
	if _, err := RenderSandboxPod("ap-sandbox", badTag, now); err == nil {
		t.Fatal("expected floating template tag to be rejected")
	}

	// Root UID must be rejected.
	badUID := validTestSandboxSpec(now)
	badUID.UID = 0
	if _, err := RenderSandboxPod("ap-sandbox", badUID, now); err == nil {
		t.Fatal("expected root UID to be rejected")
	}
}

func TestSandboxAdapterRejectsSharedCAsAndIsolatesLimiters(t *testing.T) {
	// 1. Shared server/client CA must fail closed.
	badCA, badClient := makeSandboxTrustSecrets(t, "agent-platform", true)
	cpFake := fake.NewSimpleClientset(badCA, badClient)
	createFake := fake.NewSimpleClientset()
	cleanupFake := fake.NewSimpleClientset()
	adapter, err := NewSandboxAdapterWithClientsets(cpFake, createFake, cleanupFake, "agent-platform", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.ConfigureSandboxTLS(context.Background(), SandboxTLSRefs{
		ServerCASecret: DefaultSandboxServerCASecret,
		ClientSecret:   DefaultSandboxClientSecret,
	}); err == nil {
		t.Fatal("expected shared Server CA and Client CA to be rejected")
	}

	// 2. Production NewClient -> NewSandboxAdapter creates distinct create/cleanup clientsets
	// without allocating them for resident clients that never enable Sandbox.
	prodClient, err := NewClient("https://127.0.0.1:6443", ClientAuth{BearerToken: "placeholder-token"}, "", "agent-platform")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := prodClient.NewSandboxAdapter("agent-platform", SandboxLimiterConfig{}); err == nil {
		t.Fatal("expected execNamespace == cpNamespace to be rejected")
	}
	prodAdapter, err := prodClient.NewSandboxAdapter("ap-sandbox", SandboxLimiterConfig{})
	if err != nil {
		t.Fatalf("NewSandboxAdapter: %v", err)
	}
	if prodAdapter.createClient == prodAdapter.cleanupClient || prodAdapter.createClient == prodClient.clientset || prodAdapter.cleanupClient == prodClient.clientset {
		t.Fatal("createClient, cleanupClient, and resident lifecycle clientset must be distinct rate-limited clientsets")
	}

	// 3. Separate create vs cleanup clientsets verified via official fake actions.
	goodCA, goodClient := makeSandboxTrustSecrets(t, "agent-platform", false)
	cpFake2 := fake.NewSimpleClientset(goodCA, goodClient)
	createFake2 := fake.NewSimpleClientset()
	cleanupFake2 := fake.NewSimpleClientset()
	// Mirror created objects into cleanupFake2 so Get/Delete operate on the separate clientset.
	createFake2.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sec := a.(k8stesting.CreateAction).GetObject().(*corev1.Secret).DeepCopy()
		sec.UID = "sec-uid-1"
		_, _ = cleanupFake2.CoreV1().Secrets("ap-sandbox").Create(context.Background(), sec, metav1.CreateOptions{})
		return true, sec, nil
	})
	createFake2.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pod := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		pod.UID = testPodUID
		_, _ = cleanupFake2.CoreV1().Pods("ap-sandbox").Create(context.Background(), pod, metav1.CreateOptions{})
		return true, pod, nil
	})

	a2, err := NewSandboxAdapterWithClientsets(cpFake2, createFake2, cleanupFake2, "agent-platform", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := a2.ConfigureSandboxTLS(context.Background(), SandboxTLSRefs{
		ServerCASecret: DefaultSandboxServerCASecret,
		ClientSecret:   DefaultSandboxClientSecret,
	}); err != nil {
		t.Fatalf("ConfigureSandboxTLS: %v", err)
	}

	now := time.Now().UTC()
	secRes := a2.CreateSandboxSecret(context.Background(), testSandboxID, now.Add(30*time.Minute))
	if secRes.Outcome != OutcomeSucceeded || secRes.UID != "sec-uid-1" {
		t.Fatalf("CreateSandboxSecret: %+v", secRes)
	}
	podRes := a2.CreateSandboxPod(context.Background(), validTestSandboxSpec(now))
	if podRes.Outcome != OutcomeSucceeded || podRes.UID != testPodUID {
		t.Fatalf("CreateSandboxPod: %+v", podRes)
	}
	if _, err := a2.GetSandboxPod(context.Background(), testSandboxID); err != nil {
		t.Fatalf("GetSandboxPod: %v", err)
	}

	// Verify createFake2 ONLY saw create verbs; cleanupFake2 ONLY saw get/delete (plus our mirror create above).
	for _, act := range createFake2.Actions() {
		if act.GetVerb() != "create" {
			t.Fatalf("unexpected non-create verb on createClient: %s %s", act.GetVerb(), act.GetResource().Resource)
		}
	}
	sawCleanupGet := false
	for _, act := range cleanupFake2.Actions() {
		if act.GetVerb() == "get" && act.GetResource().Resource == "pods" {
			sawCleanupGet = true
		}
	}
	if !sawCleanupGet {
		t.Fatal("expected GetSandboxPod to use cleanupClient")
	}
}

func TestSandboxAdapterOutcomeClassificationAndUIDDeletePreconditions(t *testing.T) {
	goodCA, goodClient := makeSandboxTrustSecrets(t, "agent-platform", false)
	cpFake := fake.NewSimpleClientset(goodCA, goodClient)
	execFake := fake.NewSimpleClientset()

	var deletePrecondUID types.UID
	execFake.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		da := a.(k8stesting.DeleteActionImpl)
		if da.DeleteOptions.Preconditions == nil || da.DeleteOptions.Preconditions.UID == nil {
			t.Error("DeleteSandboxPod MUST set Preconditions.UID")
		} else {
			deletePrecondUID = *da.DeleteOptions.Preconditions.UID
		}
		return false, nil, nil
	})

	adapter, err := NewSandboxAdapterWithClientsets(cpFake, execFake, execFake, "agent-platform", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.ConfigureSandboxTLS(context.Background(), SandboxTLSRefs{
		ServerCASecret: DefaultSandboxServerCASecret,
		ClientSecret:   DefaultSandboxClientSecret,
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	// Create Pod with UID.
	execFake.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		p.UID = testPodUID
		return false, nil, nil
	})
	res1 := adapter.CreateSandboxPod(context.Background(), validTestSandboxSpec(now))
	if res1.Outcome != OutcomeSucceeded || res1.UID != testPodUID {
		t.Fatalf("first create failed: %+v", res1)
	}

	// Duplicate Create -> OutcomeRejected + AlreadyExists=true (never blind recreate).
	resDup := adapter.CreateSandboxPod(context.Background(), validTestSandboxSpec(now))
	if resDup.Outcome != OutcomeRejected || !resDup.AlreadyExists {
		t.Fatalf("expected OutcomeRejected+AlreadyExists, got %+v", resDup)
	}

	// Delete with WRONG UID must be rejected without deleting the Pod!
	badDel := adapter.DeleteSandboxPod(context.Background(), testSandboxID, testOtherPodUID)
	if badDel.Outcome != OutcomeRejected || !badDel.UIDMismatch {
		t.Fatalf("expected UID mismatch rejection, got %+v", badDel)
	}
	if obs, err := adapter.GetSandboxPod(context.Background(), testSandboxID); err != nil || !obs.Exists {
		t.Fatalf("wrong-UID delete must preserve existing Pod: obs=%+v err=%v", obs, err)
	}

	// Delete with MATCHING UID passes Preconditions.UID and returns Gone=false (requested != gone).
	okDel := adapter.DeleteSandboxPod(context.Background(), testSandboxID, testPodUID)
	if okDel.Outcome != OutcomeSucceeded || okDel.Gone {
		t.Fatalf("expected OutcomeSucceeded with Gone=false (requested != gone), got %+v", okDel)
	}
	if deletePrecondUID != testPodUID {
		t.Fatalf("Preconditions.UID=%q, want %q", deletePrecondUID, testPodUID)
	}

	// Second Delete after Pod already vanished -> OutcomeSucceeded, Gone=true.
	goneDel := adapter.DeleteSandboxPod(context.Background(), testSandboxID, testPodUID)
	if goneDel.Outcome != OutcomeSucceeded || !goneDel.Gone {
		t.Fatalf("expected OutcomeSucceeded+Gone=true on missing Pod, got %+v", goneDel)
	}

	// 5xx / timeout on Create -> OutcomeUnknown.
	execFake.PrependReactor("create", "secrets", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(errors.New("apiserver timeout"))
	})
	unk := adapter.CreateSandboxSecret(context.Background(), testSandboxID, now.Add(30*time.Minute))
	if unk.Outcome != OutcomeUnknown {
		t.Fatalf("expected OutcomeUnknown on 5xx, got %+v", unk)
	}

	// Conflict returned directly by apiserver on Delete -> UIDMismatch.
	if err := execFake.Tracker().Add(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: SandboxSecretName(testSandboxID), Namespace: "ap-sandbox", UID: "sec-1", Labels: SandboxOwnershipLabels(testSandboxID)},
	}); err != nil {
		t.Fatal(err)
	}
	execFake.PrependReactor("delete", "secrets", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, SandboxSecretName(testSandboxID), errors.New("uid mismatch"))
	})
	confDel := adapter.DeleteSandboxSecret(context.Background(), testSandboxID, "sec-1")
	if confDel.Outcome != OutcomeRejected || !confDel.UIDMismatch {
		t.Fatalf("expected Conflict -> OutcomeRejected+UIDMismatch, got %+v", confDel)
	}
}

func TestSandboxAdapterEndToEndMTLSHandshakeReconnectAndWrongIdentity(t *testing.T) {
	goodCA, goodClient := makeSandboxTrustSecrets(t, "agent-platform", false)
	cpFake := fake.NewSimpleClientset(goodCA, goodClient)
	execFake := fake.NewSimpleClientset()

	execFake.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		s := a.(k8stesting.CreateAction).GetObject().(*corev1.Secret)
		s.UID = "sec-uid-e2e"
		return false, nil, nil
	})
	execFake.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		p.UID = testPodUID
		p.Status.Phase = corev1.PodRunning
		p.Status.PodIP = "127.0.0.1"
		return false, nil, nil
	})

	adapter, err := NewSandboxAdapterWithClientsets(cpFake, execFake, execFake, "agent-platform", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.ConfigureSandboxTLS(context.Background(), SandboxTLSRefs{
		ServerCASecret: DefaultSandboxServerCASecret,
		ClientSecret:   DefaultSandboxClientSecret,
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	secRes := adapter.CreateSandboxSecret(context.Background(), testSandboxID, now.Add(30*time.Minute))
	if secRes.Outcome != OutcomeSucceeded {
		t.Fatalf("CreateSandboxSecret: %+v", secRes)
	}
	podRes := adapter.CreateSandboxPod(context.Background(), validTestSandboxSpec(now))
	if podRes.Outcome != OutcomeSucceeded {
		t.Fatalf("CreateSandboxPod: %+v", podRes)
	}

	// Materialize the K8s-created Secret into a local TLS dir and start the real daemon.
	storedSec, err := execFake.CoreV1().Secrets("ap-sandbox").Get(context.Background(), SandboxSecretName(testSandboxID), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Verify CP client private key never leaked into Pod Secret.
	if _, hasLeak := storedSec.Data["cp-client.key"]; hasLeak {
		t.Fatal("CP client private key must never enter Pod Secret")
	}
	tlsDir := t.TempDir()
	for k, v := range storedSec.Data {
		if err := os.WriteFile(filepath.Join(tlsDir, k), v, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	workRoot := filepath.Join(t.TempDir(), "work")
	stateDir := filepath.Join(t.TempDir(), "state")
	_ = os.MkdirAll(workRoot, 0o750)
	_ = os.MkdirAll(stateDir, 0o750)
	layout := sandboxdaemon.NewLayout(workRoot, stateDir)
	if err := layout.CheckStartup(); err != nil {
		t.Fatal(err)
	}
	sm, err := sandboxdaemon.NewStateMachine(sandboxdaemon.StateConfig{
		SandboxID:   testSandboxID,
		PodUID:      testPodUID,
		WorkRoot:    workRoot,
		DeadlineAt:  now.Add(30 * time.Minute),
		IdleTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := sandboxdaemon.NewServer(sandboxdaemon.ServerConfig{
		ListenAddr: "127.0.0.1:0",
		TLSDir:     tlsDir,
		State:      sm,
		Layout:     layout,
	})
	if err != nil {
		t.Fatal(err)
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, portStr, _ := net.SplitHostPort(rawLn.Addr().String())
	port, _ := strconv.Atoi(portStr)
	adapter.daemonPortOverride = port

	tlsLn := tls.NewListener(rawLn, srv.HTTPServer().TLSConfig)
	go func() { _ = srv.HTTPServer().Serve(tlsLn) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.HTTPServer().Shutdown(ctx)
	}()

	// 1. VerifySandboxReady succeeds over real TLS 1.3 mTLS.
	ready, err := adapter.VerifySandboxReady(context.Background(), testSandboxID, testPodUID)
	if err != nil {
		t.Fatalf("VerifySandboxReady: %v", err)
	}
	if ready.SandboxID != testSandboxID || ready.PodUID != testPodUID || ready.WorkspacePreexisting {
		t.Fatalf("unexpected ready response: %+v", ready)
	}

	// 2. Fresh re-initialized adapter (simulating CP restart) reconnects seamlessly using CP Secrets.
	restarted, err := NewSandboxAdapterWithClientsets(cpFake, execFake, execFake, "agent-platform", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	restarted.daemonPortOverride = port
	if err := restarted.ConfigureSandboxTLS(context.Background(), SandboxTLSRefs{
		ServerCASecret: DefaultSandboxServerCASecret,
		ClientSecret:   DefaultSandboxClientSecret,
	}); err != nil {
		t.Fatalf("restarted ConfigureSandboxTLS: %v", err)
	}
	st, err := restarted.GetSandboxDaemonStatus(context.Background(), testSandboxID, testPodUID)
	if err != nil || st.Lifecycle != daemonv1.LifecycleRunning {
		t.Fatalf("restarted GetSandboxDaemonStatus: st=%+v err=%v", st, err)
	}

	// 3. Same-name Pod with wrong UID in K8s is rejected before dialing.
	if _, err := restarted.VerifySandboxReady(context.Background(), testSandboxID, testOtherPodUID); !errors.Is(err, ErrSandboxPodUIDMismatch) {
		t.Fatalf("expected ErrSandboxPodUIDMismatch, got %v", err)
	}

	// 4. Reused IP serving a DIFFERENT sandbox's certificate fails TLS peer verification!
	_, _ = execFake.CoreV1().Pods("ap-sandbox").Create(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      SandboxPodName(testSandboxID2),
			Namespace: "ap-sandbox",
			UID:       testPodUID,
			Labels:    SandboxOwnershipLabels(testSandboxID2),
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1"},
	}, metav1.CreateOptions{})
	if _, err := restarted.VerifySandboxReady(context.Background(), testSandboxID2, testPodUID); !errors.Is(err, ErrSandboxDaemonUnreachable) {
		t.Fatalf("expected TLS verification error on reused IP / wrong instance cert, got %v", err)
	}

	// 5. Stop -> Delete Pod by UID -> WaitPodGone -> Delete Secret by UID.
	stopResp, err := restarted.StopSandboxDaemon(context.Background(), testSandboxID, testPodUID, daemonv1.StopRequest{Reason: daemonv1.StopReasonDeletedByCaller})
	if err != nil || !stopResp.Accepted {
		t.Fatalf("StopSandboxDaemon: resp=%+v err=%v", stopResp, err)
	}
	if delPod := restarted.DeleteSandboxPod(context.Background(), testSandboxID, testPodUID); delPod.Outcome != OutcomeSucceeded {
		t.Fatalf("DeleteSandboxPod: %+v", delPod)
	}
	if err := restarted.WaitPodGone(context.Background(), testSandboxID, testPodUID, 10*time.Millisecond); err != nil {
		t.Fatalf("WaitPodGone: %v", err)
	}
	if delSec := restarted.DeleteSandboxSecret(context.Background(), testSandboxID, secRes.UID); delSec.Outcome != OutcomeSucceeded {
		t.Fatalf("DeleteSandboxSecret: %+v", delSec)
	}

	// 6. Verify disconnected daemon returns ErrSandboxDaemonUnreachable (distinct from PodNotFound).
	rawLn.Close()
	_, _ = execFake.CoreV1().Pods("ap-sandbox").Create(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      SandboxPodName(testSandboxID),
			Namespace: "ap-sandbox",
			UID:       testPodUID,
			Labels:    SandboxOwnershipLabels(testSandboxID),
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1"},
	}, metav1.CreateOptions{})
	_, err = restarted.GetSandboxDaemonStatus(context.Background(), testSandboxID, testPodUID)
	if !errors.Is(err, ErrSandboxDaemonUnreachable) || errors.Is(err, ErrSandboxPodNotFound) {
		t.Fatalf("expected ErrSandboxDaemonUnreachable (not PodNotFound), got %v", err)
	}
	if strings.Contains(err.Error(), "PRIVATE KEY") {
		t.Fatalf("error leaked sensitive data: %v", err)
	}
}
