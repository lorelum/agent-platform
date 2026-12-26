package k8s

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/sandboxdaemon"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
		SandboxID:                  testSandboxID,
		TemplateImage:              testTemplateImg,
		DaemonImage:                testDaemonImg,
		UID:                        1000,
		GID:                        1000,
		DeadlineAt:                 now.Add(30 * time.Minute),
		IdleTimeoutSeconds:         300,
		CPURequestMillis:           500,
		CPULimitMillis:             2000,
		MemoryRequestMiB:           1024,
		MemoryLimitMiB:             4096,
		EphemeralStorageRequestMiB: 1024,
		EphemeralStorageLimitMiB:   4096,
		WorkVolumeMiB:              4096,
		DaemonStateMiB:             256,
		TemplateEnv:                map[string]string{"LANG": "C.UTF-8"},
	}
}

func makeSandboxTrustSecretsWithTTL(t *testing.T, cpNamespace string, sharedCA bool, serverCATTL, clientCATTL, cpLeafTTL time.Duration) (*corev1.Secret, *corev1.Secret) {
	t.Helper()
	now := time.Now().UTC()
	genCA := func(serial int64, ttl time.Duration) (*x509.Certificate, *ecdsa.PrivateKey, []byte, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(ttl),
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

	sCA, sKey, sCertPEM, sKeyPEM := genCA(1, serverCATTL)
	cCA, cKey, cCertPEM := sCA, sKey, sCertPEM
	if !sharedCA {
		cCA, cKey, cCertPEM, _ = genCA(2, clientCATTL)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(daemonv1.CPClientSPIFFE)
	leafTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(3),
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(cpLeafTTL),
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
		Data:       map[string][]byte{corev1.TLSCertKey: sCertPEM, corev1.TLSPrivateKeyKey: sKeyPEM},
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

func makeSandboxTrustSecrets(t *testing.T, cpNamespace string, sharedCA bool) (*corev1.Secret, *corev1.Secret) {
	return makeSandboxTrustSecretsWithTTL(t, cpNamespace, sharedCA, 72*time.Hour, 72*time.Hour, 24*time.Hour)
}

func TestRenderSandboxPodSecurityAndLayoutBaseline(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	spec := validTestSandboxSpec(now)
	pod, err := renderSandboxPod("ap-sandbox", spec, now)
	if err != nil {
		t.Fatalf("renderSandboxPod: %v", err)
	}

	if pod.Name != "sbx-"+testSandboxID || pod.Namespace != "ap-sandbox" {
		t.Fatalf("unexpected pod meta: %s/%s", pod.Namespace, pod.Name)
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyNever ||
		*pod.Spec.AutomountServiceAccountToken ||
		*pod.Spec.EnableServiceLinks ||
		len(pod.Spec.InitContainers) != 0 ||
		*pod.Spec.SecurityContext.FSGroup != 1000 ||
		!*pod.Spec.SecurityContext.RunAsNonRoot ||
		*pod.Spec.ActiveDeadlineSeconds != 1860 {
		t.Fatalf("pod security/layout invariant violated: %+v", pod.Spec)
	}
	c := pod.Spec.Containers[0]
	if len(c.Command) != 1 || c.Command[0] != daemonv1.DaemonBinaryPath || c.WorkingDir != daemonv1.MountWorkRoot {
		t.Fatalf("unexpected container command/workdir: %v %q", c.Command, c.WorkingDir)
	}
	if !*c.SecurityContext.ReadOnlyRootFilesystem || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Fatalf("unexpected container securityContext: %+v", c.SecurityContext)
	}

	var foundImg, foundTLS bool
	for _, v := range pod.Spec.Volumes {
		if v.Name == "daemon-bin" && v.Image != nil && v.Image.Reference == testDaemonImg {
			foundImg = true
		}
		if v.Name == "tls" && v.Secret != nil && v.Secret.SecretName == SandboxSecretName(testSandboxID) && *v.Secret.DefaultMode == 0440 {
			foundTLS = true
		}
	}
	if !foundImg || !foundTLS {
		t.Fatalf("missing required volumes: img=%v tls0440=%v", foundImg, foundTLS)
	}

	// Reject reserved env, floating tag, root UID.
	badEnv := validTestSandboxSpec(now)
	badEnv.TemplateEnv = map[string]string{"AP_DAEMON_SANDBOX_ID": "spoofed"}
	if _, err := renderSandboxPod("ap-sandbox", badEnv, now); err == nil {
		t.Fatal("expected reserved AP_* env to be rejected")
	}
	badTag := validTestSandboxSpec(now)
	badTag.TemplateImage = "registry.example.internal/sandbox/ubuntu:latest"
	if _, err := renderSandboxPod("ap-sandbox", badTag, now); err == nil {
		t.Fatal("expected floating tag to be rejected")
	}
	badUID := validTestSandboxSpec(now)
	badUID.UID = 0
	if _, err := renderSandboxPod("ap-sandbox", badUID, now); err == nil {
		t.Fatal("expected root UID to be rejected")
	}
}

func TestSandboxAdapterBudgetRoutingTimeoutCapAndTLSExpirySeparation(t *testing.T) {
	// 1. Real request routing: TLS secret read + Create + normal Get hit provisionClient;
	// cleanup Get + Delete hit cleanupClient (never crossing budgets!).
	goodCA, goodClient := makeSandboxTrustSecrets(t, "agent-platform", false)
	provisionFake := fake.NewSimpleClientset(goodCA, goodClient)
	cleanupFake := fake.NewSimpleClientset()

	var provReqs, cleanReqs atomic.Int32
	provisionFake.PrependReactor("*", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		provReqs.Add(1)
		if a.GetVerb() == "create" && a.GetResource().Resource == "pods" {
			p := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
			p.UID = testPodUID
			_ = cleanupFake.Tracker().Add(p.DeepCopy())
		}
		return false, nil, nil
	})
	cleanupFake.PrependReactor("*", "*", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		cleanReqs.Add(1)
		return false, nil, nil
	})

	adapter, err := newSandboxAdapter(provisionFake, cleanupFake, "agent-platform", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.ConfigureSandboxTLS(context.Background(), SandboxTLSRefs{
		ServerCASecret: DefaultSandboxServerCASecret,
		ClientSecret:   DefaultSandboxClientSecret,
	}); err != nil {
		t.Fatalf("ConfigureSandboxTLS: %v", err)
	}
	if cleanReqs.Load() != 0 || provReqs.Load() != 2 {
		t.Fatalf("TLS Secret reads must use provisionClient only: prov=%d clean=%d", provReqs.Load(), cleanReqs.Load())
	}

	now := time.Now().UTC()
	if res := adapter.CreateSandboxPod(context.Background(), validTestSandboxSpec(now)); res.Outcome != OutcomeSucceeded {
		t.Fatalf("CreateSandboxPod: %+v", res)
	}
	if _, err := adapter.GetSandboxPod(context.Background(), testSandboxID); err != nil {
		t.Fatalf("GetSandboxPod: %v", err)
	}
	if cleanReqs.Load() != 0 {
		t.Fatalf("normal Create and Get must not touch cleanupClient, got cleanReqs=%d", cleanReqs.Load())
	}

	// Daemon calls: VerifySandboxReady & GetSandboxDaemonStatus read via provisionClient;
	// IdleFenceSandbox & StopSandboxDaemon read via cleanupClient (still verifying UID/IP).
	provBefore := provReqs.Load()
	cleanBefore := cleanReqs.Load()
	_, _ = adapter.VerifySandboxReady(context.Background(), SandboxReadyExpectation{
		SandboxID: testSandboxID, PodUID: testPodUID, DeadlineAt: now.Add(30 * time.Minute), IdleTimeoutSeconds: 300,
	})
	_, _ = adapter.GetSandboxDaemonStatus(context.Background(), testSandboxID, testPodUID)
	if provReqs.Load() != provBefore+2 || cleanReqs.Load() != cleanBefore {
		t.Fatalf("Ready/Status must query provisionClient only: provDelta=%d cleanDelta=%d", provReqs.Load()-provBefore, cleanReqs.Load()-cleanBefore)
	}
	provBefore = provReqs.Load()
	cleanBefore = cleanReqs.Load()
	_, _ = adapter.IdleFenceSandbox(context.Background(), testSandboxID, testPodUID)
	_, _ = adapter.StopSandboxDaemon(context.Background(), testSandboxID, testPodUID, daemonv1.StopRequest{Reason: daemonv1.StopReasonDeletedByCaller})
	if provReqs.Load() != provBefore || cleanReqs.Load() != cleanBefore+2 {
		t.Fatalf("IdleFence/Stop must query cleanupClient only: provDelta=%d cleanDelta=%d", provReqs.Load()-provBefore, cleanReqs.Load()-cleanBefore)
	}

	if del := adapter.DeleteSandboxPod(context.Background(), testSandboxID, testPodUID); del.Outcome != OutcomeSucceeded {
		t.Fatalf("DeleteSandboxPod: %+v", del)
	}
	if cleanReqs.Load() < 2 {
		t.Fatalf("expected cleanup Get+Delete to hit cleanupClient, got %d", cleanReqs.Load())
	}

	// 2. withRequestTimeout ALWAYS caps even when parent context has a 10-minute deadline.
	longCtx, longCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer longCancel()
	cappedCtx, cappedCancel := adapter.withRequestTimeout(longCtx)
	defer cappedCancel()
	dl, ok := cappedCtx.Deadline()
	if !ok || time.Until(dl) > sandboxK8sTimeout+time.Second {
		t.Fatalf("expected deadline capped at %s, got %v", sandboxK8sTimeout, time.Until(dl))
	}

	// 3. Server CA with 23h left MUST still load for restart reconnect, but MUST refuse new issuance!
	ca23h, cl23h := makeSandboxTrustSecretsWithTTL(t, "agent-platform", false, 23*time.Hour, 72*time.Hour, 24*time.Hour)
	a23, err := newSandboxAdapter(fake.NewSimpleClientset(ca23h, cl23h), fake.NewSimpleClientset(), "agent-platform", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := a23.ConfigureSandboxTLS(context.Background(), SandboxTLSRefs{
		ServerCASecret: DefaultSandboxServerCASecret,
		ClientSecret:   DefaultSandboxClientSecret,
	}); err != nil {
		t.Fatalf("CA with 23h left must still load for reconnect: %v", err)
	}
	if res := a23.CreateSandboxSecret(context.Background(), testSandboxID, now.Add(30*time.Minute)); res.Outcome != OutcomeNeverStarted {
		t.Fatalf("expected new issuance rejected when server CA < 24h, got %+v", res)
	}

	for _, tt := range []struct{ ca, leaf time.Duration }{{7 * time.Hour, 24 * time.Hour}, {72 * time.Hour, 7 * time.Hour}} {
		server, client := makeSandboxTrustSecretsWithTTL(t, "agent-platform", false, 72*time.Hour, tt.ca, tt.leaf)
		short, err := newSandboxAdapter(fake.NewSimpleClientset(server, client), fake.NewSimpleClientset(), "agent-platform", "ap-sandbox")
		if err != nil {
			t.Fatal(err)
		}
		if err := short.ConfigureSandboxTLS(context.Background(), SandboxTLSRefs{ServerCASecret: DefaultSandboxServerCASecret, ClientSecret: DefaultSandboxClientSecret}); err != nil {
			t.Fatal(err)
		}
		if res := short.CreateSandboxSecret(context.Background(), testSandboxID, now.Add(8*time.Hour)); res.Outcome != OutcomeNeverStarted {
			t.Fatalf("issued beyond client trust lifetime %+v: %+v", tt, res)
		}
	}

	// 4. Shared CA fails closed; production NewClient -> NewSandboxAdapter rejects same namespace.
	badCA, badCl := makeSandboxTrustSecrets(t, "agent-platform", true)
	aBad, _ := newSandboxAdapter(fake.NewSimpleClientset(badCA, badCl), fake.NewSimpleClientset(), "agent-platform", "ap-sandbox")
	if err := aBad.ConfigureSandboxTLS(context.Background(), SandboxTLSRefs{
		ServerCASecret: DefaultSandboxServerCASecret,
		ClientSecret:   DefaultSandboxClientSecret,
	}); err == nil {
		t.Fatal("expected shared CA to be rejected")
	}
	prodClient, err := NewClient("https://127.0.0.1:6443", ClientAuth{BearerToken: "placeholder"}, "", "agent-platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prodClient.NewSandboxAdapter("agent-platform"); err == nil {
		t.Fatal("expected same CP/exec namespace to be rejected")
	}
}

func TestSandboxAdapterOutcomesUIDDeleteAndUnifiedCleanup(t *testing.T) {
	goodCA, goodClient := makeSandboxTrustSecrets(t, "agent-platform", false)
	execFake := fake.NewSimpleClientset(goodCA, goodClient)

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
	execFake.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		p.UID = testPodUID
		return false, nil, nil
	})

	adapter, err := newSandboxAdapter(execFake, execFake, "agent-platform", "ap-sandbox")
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
	res1 := adapter.CreateSandboxPod(context.Background(), validTestSandboxSpec(now))
	if res1.Outcome != OutcomeSucceeded || res1.UID != testPodUID {
		t.Fatalf("first create failed: %+v", res1)
	}
	// AlreadyExists is its own explicit outcome (must inspect, not treat as absent).
	resDup := adapter.CreateSandboxPod(context.Background(), validTestSandboxSpec(now))
	if resDup.Outcome != OutcomeAlreadyExists {
		t.Fatalf("expected OutcomeAlreadyExists, got %+v", resDup)
	}
	// Wrong UID delete rejected without deleting Pod.
	badDel := adapter.DeleteSandboxPod(context.Background(), testSandboxID, testOtherPodUID)
	if badDel.Outcome != OutcomeRejected || !badDel.UIDMismatch {
		t.Fatalf("expected UID mismatch rejection, got %+v", badDel)
	}
	// Matching UID delete passes Preconditions.UID and returns Gone=false (requested != gone).
	okDel := adapter.DeleteSandboxPod(context.Background(), testSandboxID, testPodUID)
	if okDel.Outcome != OutcomeSucceeded || okDel.Gone || deletePrecondUID != testPodUID {
		t.Fatalf("unexpected delete result: %+v precond=%q", okDel, deletePrecondUID)
	}

	// Test unified smoke cleanup helper against actual fake K8s state (not report flags):
	// Case A: Pod stays stuck (timeout waiting for disappearance) -> Secret MUST still exist in K8s!
	stuckFake := fake.NewSimpleClientset()
	_ = stuckFake.Tracker().Add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: SandboxPodName(testSandboxID), Namespace: "ap-sandbox", UID: testPodUID, Labels: SandboxOwnershipLabels(testSandboxID)}})
	_ = stuckFake.Tracker().Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: SandboxSecretName(testSandboxID), Namespace: "ap-sandbox", UID: "sec-1", Labels: SandboxOwnershipLabels(testSandboxID)}})
	stuckFake.PrependReactor("delete", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil // accepted, but Pod stays in tracker (simulates terminating finalizer)
	})
	stuckAdapter, _ := newSandboxAdapter(stuckFake, stuckFake, "agent-platform", "ap-sandbox")
	if err := reclaimSandboxTrial(stuckAdapter, 60*time.Millisecond, sandboxReclaimTarget{
		sandboxID: testSandboxID, podUID: testPodUID, secretUID: "sec-1", pollInterval: 10 * time.Millisecond,
	}); err == nil {
		t.Fatal("expected error when Pod fails to vanish before deadline")
	}
	if _, err := stuckFake.CoreV1().Secrets("ap-sandbox").Get(context.Background(), SandboxSecretName(testSandboxID), metav1.GetOptions{}); err != nil {
		t.Fatalf("Secret MUST NOT be deleted while Pod has not vanished: %v", err)
	}

	// Case B: Unknown Pod+Secret creates with late-appearing owned objects -> both actually deleted in K8s!
	lateFake := fake.NewSimpleClientset()
	_ = lateFake.Tracker().Add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: SandboxPodName(testSandboxID), Namespace: "ap-sandbox", UID: testPodUID, Labels: SandboxOwnershipLabels(testSandboxID)}})
	_ = lateFake.Tracker().Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: SandboxSecretName(testSandboxID), Namespace: "ap-sandbox", UID: "sec-late", Labels: SandboxOwnershipLabels(testSandboxID)}})
	lateAdapter, _ := newSandboxAdapter(lateFake, lateFake, "agent-platform", "ap-sandbox")
	if err := reclaimSandboxTrial(lateAdapter, 2*time.Second, sandboxReclaimTarget{
		sandboxID: testSandboxID, podUnknown: true, secretUnknown: true, pollInterval: 5 * time.Millisecond,
	}); err != nil {
		t.Fatalf("expected late owned objects to be cleaned: %v", err)
	}
	if _, err := lateFake.CoreV1().Pods("ap-sandbox").Get(context.Background(), SandboxPodName(testSandboxID), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected Pod actually deleted, got err=%v", err)
	}
	if _, err := lateFake.CoreV1().Secrets("ap-sandbox").Get(context.Background(), SandboxSecretName(testSandboxID), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected Secret actually deleted, got err=%v", err)
	}

	// Case C: Unknown Pod create + single NotFound MUST fail AND MUST NOT delete Secret!
	missFake := fake.NewSimpleClientset()
	_ = missFake.Tracker().Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: SandboxSecretName(testSandboxID), Namespace: "ap-sandbox", UID: "sec-only", Labels: SandboxOwnershipLabels(testSandboxID)}})
	missAdapter, _ := newSandboxAdapter(missFake, missFake, "agent-platform", "ap-sandbox")
	if err := reclaimSandboxTrial(missAdapter, time.Second, sandboxReclaimTarget{
		sandboxID: testSandboxID, podUnknown: true, secretUID: "sec-only",
	}); err == nil {
		t.Fatal("single NotFound after Unknown Pod create must return error")
	}
	if _, err := missFake.CoreV1().Secrets("ap-sandbox").Get(context.Background(), SandboxSecretName(testSandboxID), metav1.GetOptions{}); err != nil {
		t.Fatalf("Secret must remain intact when unknown Pod absence is unconfirmed: %v", err)
	}

	// Case D: Unowned Pod discovered during unknown create -> refuses deletion and leaves both objects intact!
	unownedFake := fake.NewSimpleClientset()
	_ = unownedFake.Tracker().Add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: SandboxPodName(testSandboxID), Namespace: "ap-sandbox", UID: testOtherPodUID, Labels: map[string]string{"owner": "other"}}})
	_ = unownedFake.Tracker().Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: SandboxSecretName(testSandboxID), Namespace: "ap-sandbox", UID: "sec-1", Labels: SandboxOwnershipLabels(testSandboxID)}})
	unownedAdapter, _ := newSandboxAdapter(unownedFake, unownedFake, "agent-platform", "ap-sandbox")
	if err := reclaimSandboxTrial(unownedAdapter, time.Second, sandboxReclaimTarget{
		sandboxID: testSandboxID, podUnknown: true, secretUID: "sec-1",
	}); err == nil {
		t.Fatal("expected error refusing to delete unowned Pod")
	}
	if _, err := unownedFake.CoreV1().Pods("ap-sandbox").Get(context.Background(), SandboxPodName(testSandboxID), metav1.GetOptions{}); err != nil {
		t.Fatalf("unowned Pod must not be deleted: %v", err)
	}
	if _, err := unownedFake.CoreV1().Secrets("ap-sandbox").Get(context.Background(), SandboxSecretName(testSandboxID), metav1.GetOptions{}); err != nil {
		t.Fatalf("Secret must not be deleted when unowned Pod check fails: %v", err)
	}

	// Case E: Pre-existing AlreadyExists Pod (never claimed as podUID or podUnknown) is NEVER deleted.
	preexistFake := fake.NewSimpleClientset()
	_ = preexistFake.Tracker().Add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: SandboxPodName(testSandboxID), Namespace: "ap-sandbox", UID: testOtherPodUID, Labels: SandboxOwnershipLabels(testSandboxID)}})
	_ = preexistFake.Tracker().Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: SandboxSecretName(testSandboxID), Namespace: "ap-sandbox", UID: "sec-ours", Labels: SandboxOwnershipLabels(testSandboxID)}})
	preexistAdapter, _ := newSandboxAdapter(preexistFake, preexistFake, "agent-platform", "ap-sandbox")
	if err := reclaimSandboxTrial(preexistAdapter, time.Second, sandboxReclaimTarget{
		sandboxID: testSandboxID, secretUID: "sec-ours", pollInterval: 5 * time.Millisecond,
	}); err != nil {
		t.Fatalf("reclaim of our own Secret when pre-existing Pod was not claimed failed: %v", err)
	}
	if _, err := preexistFake.CoreV1().Pods("ap-sandbox").Get(context.Background(), SandboxPodName(testSandboxID), metav1.GetOptions{}); err != nil {
		t.Fatalf("pre-existing AlreadyExists Pod must NEVER be deleted: %v", err)
	}
	if _, err := preexistFake.CoreV1().Secrets("ap-sandbox").Get(context.Background(), SandboxSecretName(testSandboxID), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("our own Secret should be deleted, got err=%v", err)
	}

	// Case F: Repeated Get errors fail fast instead of infinite swallow-error polling, leaving Secret untouched.
	errFake := fake.NewSimpleClientset()
	_ = errFake.Tracker().Add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: SandboxPodName(testSandboxID), Namespace: "ap-sandbox", UID: testPodUID, Labels: SandboxOwnershipLabels(testSandboxID)}})
	_ = errFake.Tracker().Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: SandboxSecretName(testSandboxID), Namespace: "ap-sandbox", UID: "sec-err", Labels: SandboxOwnershipLabels(testSandboxID)}})
	errFake.PrependReactor("delete", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	var getCalls atomic.Int32
	errFake.PrependReactor("get", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		if getCalls.Add(1) == 1 {
			return false, nil, nil // initial ownership check before delete
		}
		return true, nil, apierrors.NewInternalError(errors.New("transient"))
	})
	errAdapter, _ := newSandboxAdapter(errFake, errFake, "agent-platform", "ap-sandbox")
	if err := reclaimSandboxTrial(errAdapter, 10*time.Second, sandboxReclaimTarget{
		sandboxID: testSandboxID, podUID: testPodUID, secretUID: "sec-err", pollInterval: 5 * time.Millisecond,
	}); err == nil || !strings.Contains(err.Error(), "consecutive lookup errors") {
		t.Fatalf("expected fast fail on consecutive Get errors, got %v", err)
	}
	if _, err := errFake.CoreV1().Secrets("ap-sandbox").Get(context.Background(), SandboxSecretName(testSandboxID), metav1.GetOptions{}); err != nil {
		t.Fatalf("Secret must remain intact when Pod disappearance check aborts: %v", err)
	}
	_ = schema.GroupResource{}
}

func TestSandboxAdapterEndToEndMTLSContractChecksAndErrorIsolation(t *testing.T) {
	goodCA, goodClient := makeSandboxTrustSecrets(t, "agent-platform", false)
	execFake := fake.NewSimpleClientset(goodCA, goodClient)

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

	adapter, err := newSandboxAdapter(execFake, execFake, "agent-platform", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.ConfigureSandboxTLS(context.Background(), SandboxTLSRefs{
		ServerCASecret: DefaultSandboxServerCASecret,
		ClientSecret:   DefaultSandboxClientSecret,
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	deadlineAt := now.Add(30 * time.Minute)
	secRes := adapter.CreateSandboxSecret(context.Background(), testSandboxID, deadlineAt)
	if secRes.Outcome != OutcomeSucceeded {
		t.Fatalf("CreateSandboxSecret: %+v", secRes)
	}
	spec := validTestSandboxSpec(now)
	spec.DeadlineAt = deadlineAt
	podRes := adapter.CreateSandboxPod(context.Background(), spec)
	if podRes.Outcome != OutcomeSucceeded {
		t.Fatalf("CreateSandboxPod: %+v", podRes)
	}

	storedSec, err := execFake.CoreV1().Secrets("ap-sandbox").Get(context.Background(), SandboxSecretName(testSandboxID), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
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
		WorkRoot:    daemonv1.MountWorkRoot,
		DeadlineAt:  deadlineAt,
		IdleTimeout: 300 * time.Second,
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

	// 1. Full frozen contract check passes on exact match, rejects mismatched deadline/idleTimeout!
	expect := SandboxReadyExpectation{
		SandboxID:          testSandboxID,
		PodUID:             testPodUID,
		DeadlineAt:         deadlineAt,
		IdleTimeoutSeconds: 300,
	}
	if _, err := adapter.VerifySandboxReady(context.Background(), expect); err != nil {
		t.Fatalf("VerifySandboxReady: %v", err)
	}
	wrongExpect := expect
	wrongExpect.IdleTimeoutSeconds = 600
	if _, err := adapter.VerifySandboxReady(context.Background(), wrongExpect); !errors.Is(err, ErrSandboxIdentityInvalid) {
		t.Fatalf("expected ErrSandboxIdentityInvalid on idleTimeout mismatch, got %v", err)
	}

	// 2. Pod with DeletionTimestamp set is refused before dialing!
	livePod, _ := execFake.CoreV1().Pods("ap-sandbox").Get(context.Background(), SandboxPodName(testSandboxID), metav1.GetOptions{})
	delTime := metav1.NewTime(now)
	livePod.DeletionTimestamp = &delTime
	_, _ = execFake.CoreV1().Pods("ap-sandbox").Update(context.Background(), livePod, metav1.UpdateOptions{})
	if _, err := adapter.VerifySandboxReady(context.Background(), expect); !errors.Is(err, ErrSandboxPodNotRunning) {
		t.Fatalf("expected ErrSandboxPodNotRunning for deleting Pod, got %v", err)
	}
	livePod.DeletionTimestamp = nil
	_, _ = execFake.CoreV1().Pods("ap-sandbox").Update(context.Background(), livePod, metav1.UpdateOptions{})

	// 3. Reused IP serving another sandbox's cert returns ErrSandboxTLSIdentity (NOT Unreachable) and NEVER leaks Pod IP!
	_ = execFake.Tracker().Add(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: SandboxPodName(testSandboxID2), Namespace: "ap-sandbox", UID: testPodUID, Labels: SandboxOwnershipLabels(testSandboxID2)},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1"},
	})
	_, tlsErr := adapter.GetSandboxDaemonStatus(context.Background(), testSandboxID2, testPodUID)
	if !errors.Is(tlsErr, ErrSandboxTLSIdentity) {
		t.Fatalf("expected ErrSandboxTLSIdentity on wrong-instance cert, got %v", tlsErr)
	}
	if strings.Contains(tlsErr.Error(), "127.0.0.1") {
		t.Fatalf("error message must not leak Pod IP: %v", tlsErr)
	}

	// 4. Null/empty 2xx body is rejected with ErrSandboxIdentityInvalid.
	nullLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, nullPortStr, _ := net.SplitHostPort(nullLn.Addr().String())
	nullPort, _ := strconv.Atoi(nullPortStr)
	nullSrv := &http.Server{
		TLSConfig: srv.HTTPServer().TLSConfig,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
			w.Header().Set(daemonv1.HeaderSandboxID, testSandboxID)
			w.Header().Set(daemonv1.HeaderPodUID, testPodUID)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("null"))
		}),
	}
	go func() { _ = nullSrv.Serve(tls.NewListener(nullLn, srv.HTTPServer().TLSConfig)) }()
	defer nullLn.Close()
	adapter.daemonPortOverride = nullPort
	if _, err := adapter.GetSandboxDaemonStatus(context.Background(), testSandboxID, testPodUID); !errors.Is(err, ErrSandboxIdentityInvalid) {
		t.Fatalf("expected ErrSandboxIdentityInvalid on null 2xx body, got %v", err)
	}
	adapter.daemonPortOverride = port

	// 5. Disconnected daemon returns ErrSandboxDaemonUnreachable without leaking Pod IP.
	rawLn.Close()
	_, netErr := adapter.GetSandboxDaemonStatus(context.Background(), testSandboxID, testPodUID)
	if !errors.Is(netErr, ErrSandboxDaemonUnreachable) || errors.Is(netErr, ErrSandboxTLSIdentity) {
		t.Fatalf("expected ErrSandboxDaemonUnreachable, got %v", netErr)
	}
	if strings.Contains(netErr.Error(), "127.0.0.1") {
		t.Fatalf("unreachable error must not leak Pod IP: %v", netErr)
	}
}

// Real client-go HTTP via httptest: fake clientsets have no transport retry/redirect
// layer. Sandbox mutations must never implicitly replay on Retry-After or follow 3xx
// redirects, while normal reads keep standard client-go Retry-After behavior.
func TestSandboxMutationsNeverReplayOrFollowRedirect(t *testing.T) {
	caSec, clientSec := makeSandboxTrustSecrets(t, "agent-platform", false)
	caSec.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}
	clientSec.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}

	ownedPod := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      SandboxPodName(testSandboxID),
			Namespace: "ap-sandbox",
			UID:       testPodUID,
			Labels:    SandboxOwnershipLabels(testSandboxID),
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "198.51.100.10"},
	}
	ownedSec := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      SandboxSecretName(testSandboxID),
			Namespace: "ap-sandbox",
			UID:       "sec-uid-1",
			Labels:    SandboxOwnershipLabels(testSandboxID),
		},
	}

	type mutationCase struct {
		name string
		run  func(a *SandboxAdapter) (SandboxOpOutcome, error)
	}
	now := time.Now().UTC().Truncate(time.Second)
	mutations := []mutationCase{
		{
			name: "create-secret",
			run: func(a *SandboxAdapter) (SandboxOpOutcome, error) {
				res := a.CreateSandboxSecret(context.Background(), testSandboxID, now.Add(30*time.Minute))
				return res.Outcome, res.Err
			},
		},
		{
			name: "create-pod",
			run: func(a *SandboxAdapter) (SandboxOpOutcome, error) {
				res := a.CreateSandboxPod(context.Background(), validTestSandboxSpec(now))
				return res.Outcome, res.Err
			},
		},
		{
			name: "delete-pod",
			run: func(a *SandboxAdapter) (SandboxOpOutcome, error) {
				res := a.DeleteSandboxPod(context.Background(), testSandboxID, testPodUID)
				return res.Outcome, res.Err
			},
		},
		{
			name: "delete-secret",
			run: func(a *SandboxAdapter) (SandboxOpOutcome, error) {
				res := a.DeleteSandboxSecret(context.Background(), testSandboxID, "sec-uid-1")
				return res.Outcome, res.Err
			},
		},
	}

	for _, mc := range mutations {
		for _, status := range []int{http.StatusServiceUnavailable, http.StatusTemporaryRedirect} {
			t.Run(mc.name+"/"+http.StatusText(status), func(t *testing.T) {
				var mu sync.Mutex
				writes, redirects := 0, 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					if r.URL.Path == "/unexpected" {
						redirects++
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					if r.Method == http.MethodGet {
						switch r.URL.Path {
						case "/api/v1/namespaces/agent-platform/secrets/" + DefaultSandboxServerCASecret:
							_ = json.NewEncoder(w).Encode(caSec)
						case "/api/v1/namespaces/agent-platform/secrets/" + DefaultSandboxClientSecret:
							_ = json.NewEncoder(w).Encode(clientSec)
						case "/api/v1/namespaces/ap-sandbox/pods/" + SandboxPodName(testSandboxID):
							_ = json.NewEncoder(w).Encode(ownedPod)
						case "/api/v1/namespaces/ap-sandbox/secrets/" + SandboxSecretName(testSandboxID):
							_ = json.NewEncoder(w).Encode(ownedSec)
						default:
							w.WriteHeader(http.StatusNotFound)
						}
						return
					}
					writes++
					if status == http.StatusTemporaryRedirect {
						w.Header().Set("Location", "/unexpected")
						w.WriteHeader(status)
						return
					}
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(metav1.Status{
						TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
						Status:   "Failure",
						Reason:   metav1.StatusReasonServiceUnavailable,
						Code:     int32(status),
					})
				}))
				defer srv.Close()

				prodClient, err := NewClient(srv.URL, ClientAuth{BearerToken: "synthetic-kubernetes"}, "", "agent-platform")
				if err != nil {
					t.Fatal(err)
				}
				adapter, err := prodClient.NewSandboxAdapter("ap-sandbox")
				if err != nil {
					t.Fatal(err)
				}
				if mc.name == "create-secret" {
					if err := adapter.ConfigureSandboxTLS(context.Background(), SandboxTLSRefs{
						ServerCASecret: DefaultSandboxServerCASecret,
						ClientSecret:   DefaultSandboxClientSecret,
					}); err != nil {
						t.Fatal(err)
					}
				}

				outcome, opErr := mc.run(adapter)
				if outcome != OutcomeUnknown {
					t.Fatalf("expected OutcomeUnknown on HTTP %d, got %s (err=%v)", status, outcome, opErr)
				}
				if status == http.StatusTemporaryRedirect && !errors.Is(opErr, errSandboxMutationRedirect) {
					t.Fatalf("expected errSandboxMutationRedirect on 3xx, got %v", opErr)
				}
				mu.Lock()
				defer mu.Unlock()
				if writes != 1 || redirects != 0 {
					t.Fatalf("sandbox mutation replayed or followed redirect: writes=%d redirects=%d", writes, redirects)
				}
			})
		}
	}

	// Control check: verify the exact same Retry-After: 0 response IS retried by
	// client-go on a Sandbox read (GetSandboxPod), proving mutations really suppressed it.
	t.Run("read-still-retries-retry-after", func(t *testing.T) {
		var gets atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if gets.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(metav1.Status{
					TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
					Status:   "Failure",
					Reason:   metav1.StatusReasonServiceUnavailable,
					Code:     http.StatusServiceUnavailable,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(ownedPod)
		}))
		defer srv.Close()

		prodClient, err := NewClient(srv.URL, ClientAuth{BearerToken: "synthetic-kubernetes"}, "", "agent-platform")
		if err != nil {
			t.Fatal(err)
		}
		adapter, err := prodClient.NewSandboxAdapter("ap-sandbox")
		if err != nil {
			t.Fatal(err)
		}
		obs, err := adapter.GetSandboxPod(context.Background(), testSandboxID)
		if err != nil || !obs.Exists || obs.UID != testPodUID {
			t.Fatalf("expected GetSandboxPod to succeed after Retry-After retry, obs=%+v err=%v", obs, err)
		}
		if gets.Load() != 2 {
			t.Fatalf("expected exactly 2 GET attempts (initial 503 + 1 retry), got %d", gets.Load())
		}
	})
}
