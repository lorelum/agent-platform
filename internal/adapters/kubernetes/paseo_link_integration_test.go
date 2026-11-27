package k8s_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/adapters/httpapi"
	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/codex"
	"github.com/lorelum/agent-platform/internal/native/paseo"
	"github.com/lorelum/agent-platform/internal/settings"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

const labNamespace = "paseo-lab"
const labSuffix = "paseo.example.test"
const labWorkerA = "ctr-000000000001"
const labWorkerB = "ctr-000000000002"

// A unit observation seam. The Docker lab uses the authenticated TCP Manager.
type paseoEvidence struct {
	podUID, serverID string
	ready            bool
	restarts         int
}

func (r *paseoEvidence) CallPaseo(_ context.Context, _, uid, method string, params any) (json.RawMessage, error) {
	var request struct {
		PodUID string `json:"expectedPodUID"`
	}
	data, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(data, &request) != nil || request.PodUID != uid || uid != r.podUID {
		return nil, errors.New("test runtime Pod changed")
	}
	if method == "paseo/inspect" {
		return json.Marshal(map[string]any{"serverId": r.serverID, "linkVersion": paseo.LinkVersion, "ready": r.ready})
	}
	if method != "paseo/restart" {
		return nil, errors.New("unexpected test IPC method")
	}
	r.restarts++
	return json.RawMessage(`{"accepted":true}`), nil
}

type paseoFixture struct {
	cs                                           *fake.Clientset
	kube                                         *k8s.Client
	store                                        *sqlite.Store
	env                                          *environment.Service
	creator                                      *controlplane.Creator
	link                                         *controlplane.PaseoLink
	grantKey                                     ed25519.PrivateKey
	workerCA, workerCAKey, clientCA, clientCAKey []byte
	legacy, central                              environment.ResidentCombination
}

func newPaseoFixture(t *testing.T, ipc controlplane.PaseoRuntime, sessionTTL time.Duration, root string) *paseoFixture {
	t.Helper()
	ctx := t.Context()
	f := &paseoFixture{cs: fake.NewClientset()}
	// The real API server assigns generation and object UIDs; fake does not.
	f.cs.PrependReactor("create", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		secret := action.(ktesting.CreateAction).GetObject().(*corev1.Secret)
		secret.UID = types.UID(paseo.NewLeaseID())
		return false, nil, nil
	})
	var err error
	f.store, err = sqlite.Open(ctx, filepath.Join(root, "paseo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.store.Close() })
	f.kube, err = k8s.NewClientWithClientset(f.cs, labNamespace)
	if err != nil {
		t.Fatal(err)
	}
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f.grantKey = key
	f.workerCA, f.workerCAKey = paseoTestCert(t, nil, nil, "worker-ca", 0)
	f.clientCA, f.clientCAKey = paseoTestCert(t, nil, nil, "client-ca", 0)
	if err := f.kube.ConfigurePaseoLink(f.workerCA, f.workerCAKey, f.clientCA, public); err != nil {
		t.Fatal(err)
	}
	f.legacy = environment.ResidentCombination{Base: environment.ResidentImage{Repository: "example.invalid/base", Tag: "baseline-v1.0"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "example.invalid/codex", Tag: "baseline-v1.0"}}}
	f.central = f.legacy
	f.central.PaseoLinkVersion = paseo.LinkVersion
	f.central.Base.Tag = "baseline-v2.0"
	f.env = environment.NewService(f.store, f.kube, nil, nil, &config.Config{K8sNamespace: labNamespace}, nil)
	f.creator = controlplane.NewCreator(f.store, f.env, nil, 0)
	if ipc != nil {
		f.configure(t, ipc, sessionTTL)
	}
	return f
}

func (f *paseoFixture) configure(t *testing.T, runtime controlplane.PaseoRuntime, ttl time.Duration) {
	t.Helper()
	var err error
	f.link, err = controlplane.NewPaseoLink(f.env, f.store, runtime, labNamespace, labSuffix, f.grantKey, ttl, paseo.ResourceTTL)
	if err != nil {
		t.Fatal(err)
	}
	f.creator.SetPaseoLink(f.link)
}

func (f *paseoFixture) create(t *testing.T, id, owner, uid, podIP string, combo environment.ResidentCombination) (environment.K8sRefs, string) {
	t.Helper()
	ctx := t.Context()
	if err := f.store.CreateAccount(ctx, accounts.User{ID: owner, Username: owner, Enabled: true, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetResidentCandidate(ctx, combo); err != nil {
		t.Fatal(err)
	}
	owned := accounts.WithAccess(ctx, accounts.Access{ActorID: owner, OwnerID: owner})
	catalog, err := json.Marshal(codex.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := f.store.CreateContainerIdempotent(owned, &controlplane.CreateEnvironmentInput{
		Container:      environment.Container{ID: id, Name: id, Framework: "codex", CatalogSnapshotJSON: string(catalog), ResourcesJSON: `{"requests":{"cpu":"100m","memory":"128Mi"},"limits":{"cpu":"2","memory":"2Gi"}}`, ConfigJSON: `{}`},
		ResidentAgents: []string{"codex"}, PaseoLinkEnabled: f.link != nil,
	}, "create-"+id, "test-hash", 0)
	if err != nil {
		t.Fatal(err)
	}
	var refs environment.K8sRefs
	if err = json.Unmarshal([]byte(c.K8sRefsJSON), &refs); err != nil {
		t.Fatal(err)
	}
	_, err = f.kube.Provision(ctx, environment.WorkerSpec{ContainerID: id, Name: id, Namespace: labNamespace, Framework: "codex",
		Image: environment.ImageSpec(combo.Base), AgentImages: map[string]environment.ImageSpec{"codex": environment.ImageSpec(combo.Agents["codex"])},
		Resources:     environment.ResourceSpec{Requests: environment.ResourceValues{CPU: "100m", Memory: "128Mi"}, Limits: environment.ResourceValues{CPU: "2", Memory: "2Gi"}},
		WorkerContent: true, PaseoLinkVersion: combo.PaseoLinkVersion, PaseoServerID: refs.PaseoServerID, PaseoInitServerID: combo.PaseoLinkVersion != "",
		SecretRefs: []environment.SecretRef{{EnvVar: "PASEO_PASSWORD", SecretName: id + "-paseo-password", Key: "password"}}, Config: environment.ConfigProjection{DesiredConfigJSON: "{}"},
	})
	if err != nil {
		t.Fatal(err)
	}
	refs.Complete = true
	if err := f.store.SetK8sRefs(ctx, id, refs); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetContainerStatus(ctx, id, environment.StatusRunning); err != nil {
		t.Fatal(err)
	}
	f.observePod(t, id, uid, podIP)
	password, err := f.env.ConnectionPassword(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return refs, password
}

func (f *paseoFixture) observePod(t *testing.T, id, uid, ip string) *corev1.Pod {
	t.Helper()
	ctx := t.Context()
	deployments := f.cs.AppsV1().Deployments(labNamespace)
	dep, err := deployments.Get(ctx, id, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.UID = types.UID(id + "-deployment")
	dep.Status.ObservedGeneration = dep.Generation
	if _, err = deployments.Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	controller := true
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: id + "-rs-" + uid, UID: types.UID("rs-" + uid), Labels: dep.Labels,
		OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", UID: dep.UID, Controller: &controller}}}}
	if _, err := f.cs.AppsV1().ReplicaSets(labNamespace).Create(ctx, rs, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: id + "-" + uid, UID: types.UID(uid), Labels: dep.Labels,
		OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", UID: rs.UID, Controller: &controller}}}, Spec: *dep.Spec.Template.Spec.DeepCopy(),
		Status: corev1.PodStatus{PodIP: ip, Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses:     []corev1.ContainerStatus{{Name: "codex", ImageID: "sha256:resident", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
			InitContainerStatuses: []corev1.ContainerStatus{{Name: "codex-assets", ImageID: "sha256:asset", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}}}}
	if _, err := f.cs.CoreV1().Pods(labNamespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return pod
}

func paseoTestCert(t *testing.T, ca, caKey []byte, name string, purpose x509.ExtKeyUsage) ([]byte, []byte) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
	issuer := cert
	issuerKey := key
	if ca == nil {
		cert.IsCA, cert.BasicConstraintsValid = true, true
		cert.KeyUsage |= x509.KeyUsageCertSign
	} else {
		pair, err := tls.X509KeyPair(ca, caKey)
		if err != nil {
			t.Fatal(err)
		}
		issuer, issuerKey = pair.Leaf, pair.PrivateKey.(ed25519.PrivateKey)
		cert.ExtKeyUsage = []x509.ExtKeyUsage{purpose}
		if ip := net.ParseIP(name); ip != nil {
			cert.IPAddresses = []net.IP{ip}
		} else {
			cert.DNSNames = []string{name}
		}
	}
	signed, err := x509.CreateCertificate(rand.Reader, cert, issuer, pub, issuerKey)
	if err != nil {
		t.Fatal(err)
	}
	pkcs, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signed}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs})
}

func paseoCode(t *testing.T, err error, want string) {
	t.Helper()
	var linkErr *controlplane.PaseoError
	if !errors.As(err, &linkErr) || linkErr.Code != want {
		t.Fatalf("want Paseo code %s; got %v", want, err)
	}
}

func TestCentralPaseoGrantRejectsDriftAndRevocation(t *testing.T) {
	ctx := t.Context()
	evidence := &paseoEvidence{podUID: "first", ready: true}
	f := newPaseoFixture(t, evidence, paseo.SessionTTL, t.TempDir())
	refs, password := f.create(t, labWorkerA, "owner-a", "first", "10.1.0.1", f.central)
	evidence.serverID = refs.PaseoServerID
	if !paseo.ValidServerID(refs.PaseoServerID) {
		t.Fatal("creation did not persist serverId before provisioning")
	}
	host := labWorkerA + "." + labSuffix
	_, err := f.link.Admit(ctx, host, "incorrect")
	paseoCode(t, err, controlplane.PaseoInvalidCredentials)
	_, err = f.link.Admit(ctx, "forged."+host, password)
	paseoCode(t, err, controlplane.PaseoUnknownWorker)
	const verifierLag = 500 * time.Millisecond
	admitted, err := f.link.Admit(ctx, host, password)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := paseo.VerifySessionGrant(f.grantKey.Public().(ed25519.PublicKey), admitted.Grant, time.Now().Add(-verifierLag))
	if err != nil || grant.OwnerID != "owner-a" || grant.OwnerRevision != 1 || grant.PodUID != "first" || grant.ServerID != refs.PaseoServerID ||
		admitted.Endpoint != "https://"+paseo.ServiceDNS(labWorkerA, labNamespace)+":7771" {
		t.Fatalf("unexpected grant identity: %+v (%v)", grant, err)
	}
	download, err := f.link.ResolveRoute(ctx, host, "download")
	if err != nil {
		t.Fatal(err)
	}
	if remaining := time.UnixMilli(download.ExpiresAt).Sub(time.Now().Add(-verifierLag)); remaining <= 0 || remaining > paseo.ResourceTTL {
		t.Fatalf("download grant rejected by a slow verifier: remaining %v", remaining)
	}
	if err := f.link.RestartRuntime(ctx, admitted.Grant, "native-id", true); err != nil || evidence.restarts != 1 {
		t.Fatalf("restart not accepted: %v", err)
	}
	renewed, err := f.link.Renew(ctx, admitted.Grant)
	if err != nil {
		t.Fatal(err)
	}
	second, err := paseo.VerifySessionGrant(f.grantKey.Public().(ed25519.PublicKey), renewed.Grant, time.Now())
	if err != nil || second.LeaseID != grant.LeaseID {
		t.Fatalf("renewal rebound the lease: %+v %v", second, err)
	}
	oldName := labWorkerA + "-first"
	f.observePod(t, labWorkerA, "second", "10.1.0.2")
	_, err = f.link.Renew(ctx, admitted.Grant)
	paseoCode(t, err, controlplane.PaseoTargetChanged)
	if err = f.cs.CoreV1().Pods(labNamespace).Delete(ctx, oldName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	evidence.podUID = "second"
	paseoCode(t, f.link.RestartRuntime(ctx, admitted.Grant, "expired-target", false), controlplane.PaseoTargetChanged)
	if evidence.restarts != 1 {
		t.Fatal("old grant restarted replacement")
	}
	evidence.serverID = paseo.NewServerID()
	_, err = f.link.Admit(ctx, host, password)
	paseoCode(t, err, controlplane.PaseoTargetChanged)
	evidence.serverID = refs.PaseoServerID
	admitted, err = f.link.Admit(ctx, host, password)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := f.store.GetAccount(ctx, "owner-a")
	if err != nil {
		t.Fatal(err)
	}
	owner.Revision++
	if err = f.store.UpdateAccount(ctx, owner, 1); err != nil {
		t.Fatal(err)
	}
	_, err = f.link.Renew(ctx, admitted.Grant)
	paseoCode(t, err, controlplane.PaseoRevoked)
	admitted, err = f.link.Admit(ctx, host, password)
	if err != nil {
		t.Fatal(err)
	}
	owner.Enabled = false
	owner.Revision++
	if err = f.store.UpdateAccount(ctx, owner, 2); err != nil {
		t.Fatal(err)
	}
	_, err = f.link.Renew(ctx, admitted.Grant)
	paseoCode(t, err, controlplane.PaseoRevoked)
	_, err = f.link.Admit(ctx, host, password)
	paseoCode(t, err, controlplane.PaseoRevoked)
	request := httptest.NewRequest(http.MethodPost, "/internal/paseo/v1/admit", nil)
	request.Header.Set("Authorization", "Bearer not-central-tls")
	response := httptest.NewRecorder()
	httpapi.NewPaseoInternalHandler(f.link).ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("non-mTLS request reached admission: %d", response.Code)
	}
}

func TestCentralPaseoMigrationBindsObservedIdentityAndRestoresLegacy(t *testing.T) {
	ctx := t.Context()
	evidence := &paseoEvidence{podUID: "central", serverID: paseo.NewServerID(), ready: true}
	f := newPaseoFixture(t, evidence, paseo.SessionTTL, t.TempDir())
	// A published base supports both modes. Using the same images exercises
	// the mode check even when the live Pod has the expected image tags.
	f.central.Base = f.legacy.Base
	listener, err := net.Listen("tcp", "127.0.0.49:6767")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ip, _, _ := net.SplitHostPort(listener.Addr().String())
	ref, password := f.create(t, labWorkerA, "legacy-owner", "legacy", ip, f.legacy)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != labWorkerA+"."+labSuffix || r.URL.Path != "/api/status" || r.Header.Get("Authorization") != "Bearer "+password {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "server_info", "serverId": evidence.serverID})
	})}
	go srv.Serve(listener)
	defer srv.Close()
	if err = f.store.SetResidentCandidate(ctx, f.central); err != nil {
		t.Fatal(err)
	}
	if err = f.store.SetContainerStatus(ctx, labWorkerA, environment.StatusReleased); err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.creator.UpdateCombination(ctx, labWorkerA, "switch", 0, f.central); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("unobserved released legacy accepted: %v", err)
	}
	if err = f.store.SetContainerStatus(ctx, labWorkerA, environment.StatusRunning); err != nil {
		t.Fatal(err)
	}
	incompatible := f.central
	incompatible.GHVersion = environment.ManagedGHVersion
	if err = f.store.SetResidentCandidate(ctx, incompatible); err != nil {
		t.Fatal(err)
	}
	if _, err = f.creator.CheckResidentUpdate(ctx, labWorkerA); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("check offered a migration whose rollback would drop managed gh: %v", err)
	}
	if _, _, err = f.creator.UpdateCombination(ctx, labWorkerA, "incompatible", 0, incompatible); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("accepted a migration whose rollback would drop managed gh: %v", err)
	}
	if err = f.store.SetResidentCandidate(ctx, f.central); err != nil {
		t.Fatal(err)
	}
	check, err := f.creator.CheckResidentUpdate(ctx, labWorkerA)
	if err != nil || check.Status != "available" || check.Target.PaseoLinkVersion != paseo.LinkVersion {
		t.Fatalf("same-image mode change did not offer an update: %+v, %v", check, err)
	}
	if address, central, err := f.link.VhostRoute(ctx, labWorkerA); central || err != nil || address != paseo.ServiceDNS(labWorkerA, labNamespace)+":6767" {
		t.Fatalf("legacy route: %q %v %v", address, central, err)
	}
	accepted, _, err := f.creator.UpdateCombination(ctx, labWorkerA, "switch", 0, f.central)
	if err != nil {
		t.Fatal(err)
	}
	var saved environment.K8sRefs
	if err = json.Unmarshal([]byte(accepted.K8sRefsJSON), &saved); err != nil || saved.PaseoServerID != evidence.serverID || saved.PaseoLegacyTarget == nil || saved.VolumeClaims["paseo-home"] != ref.VolumeClaims["paseo-home"] {
		t.Fatalf("migration lost original identity, target or claim: %+v, %v", saved, err)
	}
	_, _, err = f.link.VhostRoute(ctx, labWorkerA)
	paseoCode(t, err, controlplane.PaseoTargetChanged)
	if err = f.env.Reconcile(ctx, accepted); err != nil {
		t.Fatal(err)
	}
	dep, err := f.cs.AppsV1().Deployments(labNamespace).Get(ctx, labWorkerA, metav1.GetOptions{})
	if err != nil || dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType || dep.Spec.Template.Spec.Containers[0].ReadinessProbe.Exec == nil {
		t.Fatalf("cutover did not preserve Recreate with link readiness: %v", err)
	}
	svc, err := f.cs.CoreV1().Services(labNamespace).Get(ctx, labWorkerA, metav1.GetOptions{})
	if err != nil || len(svc.Spec.Ports) != 2 || svc.Spec.Ports[0].Port != paseo.LinkPort || svc.Spec.Ports[1].Port != 4600 {
		t.Fatalf("unexpected central Service ports: %v", err)
	}
	f.observePod(t, labWorkerA, "central", "10.1.0.3")
	_, _, err = f.link.VhostRoute(ctx, labWorkerA)
	paseoCode(t, err, controlplane.PaseoTargetChanged)
	if err = f.cs.CoreV1().Pods(labNamespace).Delete(ctx, labWorkerA+"-legacy", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, central, err := f.link.VhostRoute(ctx, labWorkerA); !central || err != nil {
		t.Fatalf("current linked route: %v %v", central, err)
	}
	rolled, _, err := f.creator.UpdateCombination(ctx, labWorkerA, "rollback", 1, f.legacy)
	if err != nil {
		t.Fatal(err)
	}
	saved = environment.K8sRefs{}
	if err = json.Unmarshal([]byte(rolled.K8sRefsJSON), &saved); err != nil || saved.PaseoServerID != evidence.serverID || saved.Combination.PaseoLinkVersion != "" {
		t.Fatalf("rollback lost identity: %+v, %v", saved, err)
	}
	_, _, err = f.link.VhostRoute(ctx, labWorkerA)
	paseoCode(t, err, controlplane.PaseoTargetChanged)
	if err = f.env.Reconcile(ctx, rolled); err != nil {
		t.Fatal(err)
	}
	dep, err = f.cs.AppsV1().Deployments(labNamespace).Get(ctx, labWorkerA, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, mount := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
		if mount.Name == "paseo-link" {
			t.Fatal("rollback retained central mount")
		}
	}
}
