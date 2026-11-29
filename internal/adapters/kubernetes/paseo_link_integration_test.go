package k8s_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/adapters/httpapi"
	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/codex"
	"github.com/lorelum/agent-platform/internal/native/paseo"
	"github.com/lorelum/agent-platform/internal/settings"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"log/slog"
)

const labNamespace = "paseo-lab"
const labSuffix = "paseo.example.test"
const labWorkerA = "ctr-000000000001"
const labWorkerB = "ctr-000000000002"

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

func newPaseoFixture(t *testing.T, sessionTTL time.Duration, root string) *paseoFixture {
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
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f.grantKey = key
	f.workerCA, f.workerCAKey = paseoTestCert(t, nil, nil, "worker-ca", 0)
	f.clientCA, f.clientCAKey = paseoTestCert(t, nil, nil, "client-ca", 0)
	if err := f.kube.ConfigurePaseoLink(f.workerCA, f.workerCAKey, f.clientCA); err != nil {
		t.Fatal(err)
	}
	f.legacy = environment.ResidentCombination{Base: environment.ResidentImage{Repository: "example.invalid/paseo-resident", Tag: "baseline-v1.0"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "example.invalid/codex", Tag: "baseline-v1.0"}}}
	f.central = f.legacy
	f.central.PaseoLinkVersion = paseo.RemoteLinkVersion
	f.central.Base.Tag = "baseline-v2.0"
	tokens, err := k8s.NewIPCTokenSource(f.kube)
	if err != nil {
		t.Fatal(err)
	}
	manager := workerops.NewManager(slog.Default(), tokens)
	registrar := workerops.NewManagerRegistrar(manager, tokens, labNamespace, "", slog.Default())
	f.env = environment.NewService(f.store, f.kube, f.kube, registrar, &config.Config{K8sNamespace: labNamespace}, nil)
	f.creator = controlplane.NewCreator(f.store, f.env, agentconfig.NewApplication(f.store, nil, f.env, nil, nil), 0)
	f.configure(t, sessionTTL)
	return f
}

func (f *paseoFixture) configure(t *testing.T, ttl time.Duration) {
	t.Helper()
	var err error
	f.link, err = controlplane.NewPaseoLink(f.env, f.store, labNamespace, labSuffix, f.grantKey, ttl)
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
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: id + "-" + uid, UID: types.UID(uid), Labels: dep.Labels, Annotations: dep.Spec.Template.Annotations,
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

func TestRemotePaseoLifecycle(t *testing.T) {
	ctx := t.Context()
	f := newPaseoFixture(t, paseo.SessionTTL, t.TempDir())
	// Identical image references still require an explicit mode change.
	f.central.Base = f.legacy.Base
	listener, err := net.Listen("tcp", "127.0.0.49:6767")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ip, _, _ := net.SplitHostPort(listener.Addr().String())
	original, password := f.create(t, labWorkerA, "owner-a", "standalone", ip, f.legacy)
	_, passwordB := f.create(t, labWorkerB, "owner-b", "stable-b", "10.1.2.5", f.central)
	serverID := paseo.NewServerID()
	var reportedID atomic.Value
	reportedID.Store(serverID)
	host := labWorkerA + "." + labSuffix
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host || r.URL.Path != "/api/status" || r.Header.Get("Authorization") != "Bearer "+password {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "server_info", "serverId": reportedID.Load().(string)})
	})}
	go srv.Serve(listener)
	defer srv.Close()
	kube := f.cs.CoreV1()
	getIdentity := func() *corev1.Secret {
		t.Helper()
		out, err := kube.Secrets(labNamespace).Get(ctx, original.IdentitySecret, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	identity := getIdentity()
	b, err := f.link.AdmitRemote(ctx, labWorkerB+"."+labSuffix, passwordB)
	if err != nil {
		t.Fatal(err)
	}
	unlock := f.env.Lock(labWorkerA)
	_, remote, routeErr := controlplane.PaseoVhostRoute(ctx, f.env, labNamespace, labSuffix, labWorkerA, true)
	unlock()
	if routeErr != nil || remote {
		t.Fatalf("ordinary standalone operations blocked entry: %v", routeErr)
	}

	check, err := f.creator.CheckResidentUpdate(ctx, labWorkerA)
	if err != nil || check.Status != "no_update" || check.SwitchTarget == nil {
		t.Fatalf("cross-mode check should only offer explicit switch: %+v, %v", check, err)
	}
	if _, _, err := f.creator.ConfirmCombination(ctx, labWorkerA, "ordinary", 0, f.central, "update"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("ordinary update changed modes: %v", err)
	}
	accepted, _, err := f.creator.ConfirmCombination(ctx, labWorkerA, "switch", check.Revision, *check.SwitchTarget, "switch")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.link.AdmitRemote(ctx, host, password); err == nil {
		t.Fatal("old standalone Pod served remote admission")
	}
	if err := f.env.Reconcile(ctx, accepted); err != nil {
		t.Fatal(err)
	}
	dep, err := f.cs.AppsV1().Deployments(labNamespace).Get(ctx, labWorkerA, metav1.GetOptions{})
	if err != nil || dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Fatalf("expected Recreate writer handoff: %v", err)
	}
	svc, err := kube.Services(labNamespace).Get(ctx, labWorkerA, metav1.GetOptions{})
	if err != nil || len(svc.Spec.Ports) != 2 || svc.Spec.Ports[0].Port != paseo.LinkPort || svc.Spec.Ports[1].Port != 4600 {
		t.Fatalf("expected remote endpoint and independent IPC: %v", err)
	}
	f.observePod(t, labWorkerA, "remote", "10.1.2.3")
	obs, err := f.env.ObserveResident(ctx, labWorkerA, "remote", true)
	if err != nil || obs.State == "complete" {
		t.Fatalf("reported completion with two writers: %+v %v", obs, err)
	}
	if _, err := f.link.AdmitRemote(ctx, host, password); err == nil {
		t.Fatal("admitted with two writers")
	}
	deletePod := func(uid string) {
		t.Helper()
		if err := kube.Pods(labNamespace).Delete(ctx, labWorkerA+"-"+uid, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	deletePod("standalone")
	staleService := svc.DeepCopy()
	staleService.Spec.Ports[0].Port = 6767
	if _, err := kube.Services(labNamespace).Update(ctx, staleService, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.link.AdmitRemote(ctx, host, password); err == nil {
		t.Error("admitted before Service cutover")
	}
	if obs, err := f.env.ObserveResident(ctx, labWorkerA, "remote", true); err != nil || obs.State == "complete" {
		t.Errorf("completed before Service cutover: %+v %v", obs, err)
	}
	if err := f.env.Reconcile(ctx, accepted); err != nil {
		t.Fatal(err)
	}
	obs, err = f.env.ObserveResident(ctx, labWorkerA, "standalone", true)
	if err != nil || obs.State == "complete" {
		t.Fatalf("completed against stale IPC: %+v %v", obs, err)
	}
	obs, err = f.env.ObserveResident(ctx, labWorkerA, "remote", true)
	if err != nil || obs.State != "complete" {
		t.Fatalf("verified replacement not complete: %+v %v", obs, err)
	}
	first, err := f.link.AdmitRemote(ctx, host, password)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.env.Restart(ctx, labWorkerA); err != nil {
		t.Fatal(err)
	}
	if _, err := f.link.RenewRemote(ctx, first.Grant); err == nil {
		t.Fatal("old Ready Pod renewed after Restart")
	}
	deletePod("remote")
	f.observePod(t, labWorkerA, "restarted", "10.1.2.4")
	if _, err := f.link.RenewRemote(ctx, first.Grant); err == nil {
		t.Fatal("old grant survived same-mode replacement")
	}
	if _, err := f.link.AdmitRemote(ctx, host, password); err != nil {
		t.Fatal(err)
	}
	if err := f.env.Release(ctx, labWorkerA); err != nil {
		t.Fatal(err)
	}
	if _, err := f.link.AdmitRemote(ctx, host, password); err == nil {
		t.Fatal("released worker admitted")
	}
	if _, err := f.env.RequestWake(ctx, labWorkerA); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("wake accepted before old writer exited: %v", err)
	}
	deletePod("restarted")
	update := f.central
	update.Base.Tag = "baseline-v2.1"
	if err := f.store.SetResidentCandidate(ctx, update); err != nil {
		t.Fatal(err)
	}
	accepted, _, err = f.creator.ConfirmCombination(ctx, labWorkerA, "same-mode", 1, update, "update")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.env.Reconcile(ctx, accepted); err != nil {
		t.Fatal(err)
	}
	dep, err = f.cs.AppsV1().Deployments(labNamespace).Get(ctx, labWorkerA, metav1.GetOptions{})
	if err != nil || dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		t.Fatalf("released update woke instance: %v", err)
	}
	if err := f.store.SetResidentCandidate(ctx, f.legacy); err != nil {
		t.Fatal(err)
	}
	waking, err := f.env.RequestWake(ctx, labWorkerA)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.env.Reconcile(ctx, waking); err != nil {
		t.Fatal(err)
	}
	dep, err = f.cs.AppsV1().Deployments(labNamespace).Get(ctx, labWorkerA, metav1.GetOptions{})
	if err != nil || dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 || dep.Spec.Template.Spec.Containers[0].Image != update.Base.Repository+":"+update.Base.Tag {
		t.Fatalf("wake did not use pinned remote combination: %v", err)
	}
	f.observePod(t, labWorkerA, "awake", "10.1.2.6")
	if err := f.store.SetContainerStatus(ctx, labWorkerA, environment.StatusRunning); err != nil {
		t.Fatal(err)
	}
	awake, err := f.link.AdmitRemote(ctx, host, password)
	if err != nil {
		t.Fatal(err)
	}
	unlock = f.env.Lock(labWorkerA)
	_, renewErr := f.link.RenewRemote(ctx, awake.Grant)
	unlock()
	if renewErr != nil {
		t.Fatalf("ordinary remote operations blocked lease renewal: %v", renewErr)
	}
	check, err = f.creator.CheckResidentUpdate(ctx, labWorkerA)
	if err != nil || check.RollbackTarget == nil || check.Status != "no_update" {
		t.Fatalf("expected saved rollback: %+v %v", check, err)
	}
	rolled, _, err := f.creator.ConfirmCombination(ctx, labWorkerA, "rollback", check.Revision, *check.RollbackTarget, "rollback")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.link.RenewRemote(ctx, awake.Grant); err == nil {
		t.Fatal("rollback kept remote grant valid")
	}
	if _, _, err := controlplane.PaseoVhostRoute(ctx, f.env, labNamespace, labSuffix, labWorkerA, true); err == nil {
		t.Fatal("standalone route exposed before rollback")
	}
	if err := f.env.Reconcile(ctx, rolled); err != nil {
		t.Fatal(err)
	}
	deletePod("awake")
	f.observePod(t, labWorkerA, "rolled", ip)
	reportedID.Store(paseo.NewServerID())
	if _, _, err := controlplane.PaseoVhostRoute(ctx, f.env, labNamespace, labSuffix, labWorkerA, true); err == nil {
		t.Fatal("a replacement standalone identity reached the original Host")
	}
	reportedID.Store(serverID)
	if address, remote, err := controlplane.PaseoVhostRoute(ctx, f.env, labNamespace, labSuffix, labWorkerA, true); err != nil || remote || address != paseo.ServiceDNS(labWorkerA, labNamespace)+":6767" {
		t.Fatalf("rollback did not restore standalone route: %q %v %v", address, remote, err)
	}
	var saved environment.K8sRefs
	if err := json.Unmarshal([]byte(rolled.K8sRefsJSON), &saved); err != nil || saved.PaseoServerID != serverID || !reflect.DeepEqual(saved.VolumeClaims, original.VolumeClaims) {
		t.Fatalf("original volume roles or server ID changed: %v", err)
	}
	if actual := getIdentity(); actual.UID != identity.UID || !reflect.DeepEqual(actual.Data, identity.Data) {
		t.Fatal("X25519 identity Secret changed")
	}
	if actual, err := f.env.ConnectionPassword(ctx, labWorkerA); err != nil || actual != password {
		t.Fatalf("password changed: %v", err)
	}
	if _, err := f.link.RenewRemote(ctx, b.Grant); err != nil {
		t.Fatalf("operations on A affected B's grant: %v", err)
	}
	if err := f.env.Release(ctx, labWorkerA); err != nil {
		t.Fatal(err)
	}
	deletePod("rolled")
	if err := f.env.Purge(ctx, labWorkerA); err != nil {
		t.Fatal(err)
	}
	if _, err := kube.Secrets(labNamespace).Get(ctx, labWorkerA+"-paseo-link", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("purge retained link Secret: %v", err)
	}
}

func TestRemotePaseoLegacyFactsRequireMaintenance(t *testing.T) {
	ctx := t.Context()
	f := newPaseoFixture(t, paseo.SessionTTL, t.TempDir())
	refs, _ := f.create(t, labWorkerA, "owner-a", "old", "10.1.2.3", f.legacy)
	refs.Combination.PaseoLinkVersion = "central-v1"
	if err := f.store.SetK8sRefs(ctx, labWorkerA, refs); err != nil {
		t.Fatal(err)
	}
	if _, _, err := controlplane.PaseoVhostRoute(ctx, f.env, labNamespace, labSuffix, labWorkerA, false); err == nil {
		t.Fatal("unsupported legacy target reached standalone fallback")
	} else {
		paseoCode(t, err, controlplane.PaseoMaintenance)
	}
	if obs, err := f.env.ObserveResident(ctx, labWorkerA, "old", true); err != nil || obs.State != "maintenance_required" {
		t.Fatalf("expected maintenance observation: %+v %v", obs, err)
	}
	if _, err := f.creator.CheckResidentUpdate(ctx, labWorkerA); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("legacy update check: %v", err)
	}
	if err := f.env.Restart(ctx, labWorkerA); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("legacy restart: %v", err)
	}
}

func (f *paseoFixture) authorityHTTPS(t *testing.T, listener net.Listener, dnsName string) (*httptest.Server, map[string][]byte) {
	t.Helper()
	ca, caKey := paseoTestCert(t, nil, nil, "cp-ca", 0)
	serverCert, serverKey := paseoTestCert(t, ca, caKey, dnsName, x509.ExtKeyUsageServerAuth)
	clientCert, clientKey := paseoTestCert(t, f.clientCA, f.clientCAKey, "central", x509.ExtKeyUsageClientAuth)
	pair, err := tls.X509KeyPair(serverCert, serverKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(f.clientCA)
	server := httptest.NewUnstartedServer(httpapi.NewPaseoInternalHandler(f.link))
	if listener != nil {
		_ = server.Listener.Close()
		server.Listener = listener
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, map[string][]byte{"control-ca.crt": ca, "tls.crt": clientCert, "tls.key": clientKey, "worker-ca.crt": f.workerCA}
}

func TestRemotePaseoMTLSAuthorization(t *testing.T) {
	f := newPaseoFixture(t, paseo.SessionTTL, t.TempDir())
	ctx := t.Context()
	refs, password := f.create(t, labWorkerA, "owner-a", "old", "10.1.2.3", f.central)
	f.create(t, labWorkerB, "owner-b", "second", "10.1.2.4", f.legacy)
	server, files := f.authorityHTTPS(t, nil, "127.0.0.1")
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(files["control-ca.crt"])
	tlsClient := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	body, err := json.Marshal(map[string]string{"host": labWorkerA + "." + labSuffix, "password": password})
	if err != nil {
		t.Fatal(err)
	}
	type authorityResponse struct {
		controlplane.PaseoRoute
		Hosts []string `json:"hosts"`
	}
	call := func(cfg *tls.Config, path string, data []byte, want int) authorityResponse {
		t.Helper()
		transport := &http.Transport{TLSClientConfig: cfg}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/internal/paseo/v1/"+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if want == 0 {
			if err == nil {
				res.Body.Close()
				t.Fatal("client without dedicated certificate reached CP")
			}
			return authorityResponse{}
		}
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s returned %d, want %d", path, res.StatusCode, want)
		}
		var route authorityResponse
		if want == http.StatusOK {
			if err := json.NewDecoder(res.Body).Decode(&route); err != nil {
				t.Fatal(err)
			}
		}
		return route
	}
	call(tlsClient, "remote-admit", body, 0)
	host := labWorkerA + "." + labSuffix
	scheduleBody := []byte(`{"hostname":"` + host + `"}`)
	call(tlsClient, "schedule-admit", scheduleBody, 0)
	call(tlsClient, "hub-admit", scheduleBody, 0)
	pair, err := tls.X509KeyPair(files["tls.crt"], files["tls.key"])
	if err != nil {
		t.Fatal(err)
	}
	tlsClient.Certificates = []tls.Certificate{pair}
	hosts := call(tlsClient, "schedule-hosts", []byte(`{}`), http.StatusOK).Hosts
	if len(hosts) != 1 || hosts[0] != host {
		t.Fatalf("unexpected schedule inventory: %v", hosts)
	}
	schedule := call(tlsClient, "schedule-admit", scheduleBody, http.StatusOK)
	pub := f.grantKey.Public().(ed25519.PublicKey)
	scheduled, err := paseo.VerifyScheduleGrant(pub, schedule.Grant, time.Now())
	if err != nil || scheduled.PrincipalID != "owner-a" || scheduled.PodUID != "old" ||
		scheduled.WorkerID != labWorkerA || scheduled.ServerID != refs.PaseoServerID ||
		strings.Join(scheduled.Permissions, ",") != "daemon.read,workspace.read,workspace.write,workspace.manage,automation.manage" {
		t.Fatalf("invalid schedule grant binding or permissions: %v", err)
	}
	scheduleRenew := []byte(`{"grant":"` + schedule.Grant + `"}`)
	call(tlsClient, "remote-renew", scheduleRenew, http.StatusForbidden)
	nextSchedule := call(tlsClient, "schedule-renew", scheduleRenew, http.StatusOK)
	nextGrant, err := paseo.VerifyScheduleGrant(pub, nextSchedule.Grant, time.Now())
	if err != nil || nextGrant.LeaseID != scheduled.LeaseID {
		t.Fatalf("schedule renewal did not preserve lease: %v", err)
	}
	hub := call(tlsClient, "hub-admit", scheduleBody, http.StatusOK)
	hubGrant, err := paseo.VerifyHubGrant(pub, hub.Grant, time.Now())
	if err != nil || hubGrant.PrincipalID != "owner-a" || hubGrant.PodUID != "old" ||
		hubGrant.WorkerID != labWorkerA || hubGrant.ServerID != refs.PaseoServerID ||
		hubGrant.RemoteTarget == nil || scheduled.RemoteTarget == nil || *hubGrant.RemoteTarget != *scheduled.RemoteTarget ||
		hubGrant.OwnerRevision != scheduled.OwnerRevision || hubGrant.PasswordSecretUID != scheduled.PasswordSecretUID ||
		hubGrant.ExpiresAt != hub.ExpiresAt || hub.Endpoint != schedule.Endpoint ||
		len(hubGrant.Permissions) != 1 || hubGrant.Permissions[0] != "hub.execute" {
		t.Fatalf("invalid Hub grant binding or permissions: %v", err)
	}
	hubRenew := []byte(`{"grant":"` + hub.Grant + `"}`)
	call(tlsClient, "remote-renew", hubRenew, http.StatusForbidden)
	call(tlsClient, "schedule-renew", hubRenew, http.StatusForbidden)
	call(tlsClient, "hub-renew", scheduleRenew, http.StatusForbidden)
	nextHub := call(tlsClient, "hub-renew", hubRenew, http.StatusOK)
	renewedHub, err := paseo.VerifyHubGrant(pub, nextHub.Grant, time.Now())
	if err != nil || renewedHub.LeaseID != hubGrant.LeaseID ||
		len(renewedHub.Permissions) != 1 || renewedHub.Permissions[0] != "hub.execute" {
		t.Fatalf("Hub renewal did not preserve lease and scope: %v", err)
	}
	scheduled.ExpiresAt = time.Now().Add(-time.Second).UnixMilli()
	expired, err := paseo.SignGrant(f.grantKey, scheduled)
	if err != nil {
		t.Fatal(err)
	}
	call(tlsClient, "schedule-renew", []byte(`{"grant":"`+expired+`"}`), http.StatusForbidden)
	if err := f.store.SetContainerStatus(ctx, labWorkerA, environment.StatusReleased); err != nil {
		t.Fatal(err)
	}
	if hosts := call(tlsClient, "schedule-hosts", []byte(`{}`), http.StatusOK).Hosts; hosts == nil || len(hosts) != 0 {
		t.Fatalf("expected empty host array for released and standalone workers, got %v", hosts)
	}
	call(tlsClient, "schedule-admit", scheduleBody, http.StatusServiceUnavailable)
	call(tlsClient, "hub-admit", scheduleBody, http.StatusServiceUnavailable)
	call(tlsClient, "hub-renew", hubRenew, http.StatusServiceUnavailable)
	if err := f.store.SetContainerStatus(ctx, labWorkerA, environment.StatusRunning); err != nil {
		t.Fatal(err)
	}
	call(tlsClient, "admit", body, http.StatusNotFound)
	wrong, err := json.Marshal(map[string]string{"host": labWorkerA + "." + labSuffix, "password": paseo.NewLeaseID()})
	if err != nil {
		t.Fatal(err)
	}
	call(tlsClient, "remote-admit", wrong, http.StatusUnauthorized)
	route := call(tlsClient, "remote-admit", body, http.StatusOK)
	grant, err := paseo.VerifySessionGrant(pub, route.Grant, time.Now())
	fingerprint, fpErr := f.kube.ReadPaseoExecutionFingerprint(ctx, labWorkerA, refs.Deployment)
	if err != nil || fpErr != nil || grant.RemoteTarget == nil || grant.RemoteTarget.CertFingerprint256 != fingerprint ||
		grant.PodUID != "old" || grant.WorkerID != labWorkerA || grant.PrincipalID != "owner-a" || grant.ServerID != refs.PaseoServerID ||
		route.ExpiresAt != grant.ExpiresAt || route.Endpoint != "wss://"+paseo.ServiceDNS(labWorkerA, labNamespace)+":7771" {
		t.Fatalf("invalid remote grant binding: %v %v", err, fpErr)
	}
	renew, err := json.Marshal(map[string]string{"grant": route.Grant})
	if err != nil {
		t.Fatal(err)
	}
	call(tlsClient, "schedule-renew", renew, http.StatusForbidden)
	call(tlsClient, "hub-renew", renew, http.StatusForbidden)
	next := call(tlsClient, "remote-renew", renew, http.StatusOK)
	renewed, err := paseo.VerifySessionGrant(pub, next.Grant, time.Now())
	if err != nil || renewed.LeaseID != grant.LeaseID {
		t.Fatalf("renewal did not preserve lease: %v", err)
	}
	owner, err := f.store.GetAccount(ctx, "owner-a")
	if err != nil {
		t.Fatal(err)
	}
	owner.Enabled = false
	if err := f.store.UpdateAccount(ctx, owner, owner.Revision); err != nil {
		t.Fatal(err)
	}
	call(tlsClient, "remote-renew", renew, http.StatusForbidden)
	call(tlsClient, "schedule-renew", scheduleRenew, http.StatusForbidden)
	call(tlsClient, "schedule-admit", scheduleBody, http.StatusForbidden)
	call(tlsClient, "hub-renew", hubRenew, http.StatusForbidden)
	call(tlsClient, "hub-admit", scheduleBody, http.StatusForbidden)
	pods := f.cs.CoreV1().Pods(labNamespace)
	list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: k8s.LabelContainerID + "=" + labWorkerA})
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("expected one worker Pod: %v", err)
	}
	pod := &list.Items[0]
	pod.Status.Conditions = nil
	if _, err := pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if hosts := call(tlsClient, "schedule-hosts", []byte(`{}`), http.StatusOK).Hosts; len(hosts) != 1 || hosts[0] != host {
		t.Fatalf("inventory must include the DB-running worker before its Pod is Ready: %v", hosts)
	}
	call(tlsClient, "schedule-admit", scheduleBody, http.StatusConflict)
	call(tlsClient, "hub-admit", scheduleBody, http.StatusConflict)
	call(tlsClient, "hub-renew", hubRenew, http.StatusConflict)
}

func TestRemotePaseoMaintenanceGrantUsesCurrentIPC(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 400*time.Second)
	defer cancel()
	f := newPaseoFixture(t, paseo.SessionTTL, t.TempDir())
	refs, _ := f.create(t, labWorkerA, "owner-a", "current", "10.1.2.3", f.central)
	ipc := &maintenanceIPCNote{}
	runtime := controlplane.NewPaseoMaintenanceRuntime(f.link, ipc)
	unlock := f.env.Lock(labWorkerA)
	defer unlock()
	if _, err := runtime.Call(ctx, labWorkerA, "skills/apply", map[string]any{"reload": false}); err != nil || ipc.uid != "" || ipc.token != "" {
		t.Fatalf("file delivery requested a native grant: %v", err)
	}
	if _, err := runtime.Call(ctx, labWorkerA, "skills/apply", map[string]any{"reload": true}); err != nil {
		t.Fatal(err)
	}
	payload, encodedSig, ok := strings.Cut(ipc.token, ".")
	sig, err := base64.RawURLEncoding.DecodeString(encodedSig)
	if !ok || err != nil || !ed25519.Verify(f.grantKey.Public().(ed25519.PublicKey), []byte(payload), sig) {
		t.Fatal("maintenance authorization was missing or unsigned")
	}
	data, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		t.Fatal(err)
	}
	var claim paseo.MaintenanceGrant
	if err := json.Unmarshal(data, &claim); err != nil {
		t.Fatal(err)
	}
	deadline, _ := ctx.Deadline()
	if time.Until(time.UnixMilli(claim.ExpiresAt)) < 390*time.Second {
		t.Fatal("maintenance grant expires before the MCP operation budget")
	}
	if claim.Purpose != "maintenance" || claim.Hostname != labWorkerA+"."+labSuffix || claim.ServerID != refs.PaseoServerID ||
		ipc.uid != "current" || claim.PodUID != ipc.uid || claim.PrincipalID != "owner-a" || claim.ExpiresAt > deadline.UnixMilli() ||
		!slices.Equal(claim.Permissions, []string{"daemon.read", "workspace.read", "workspace.write"}) {
		t.Fatal("maintenance authority escaped the accepted target, deadline or scope")
	}
	if _, err := f.link.RenewRemote(ctx, ipc.token); err == nil {
		t.Fatal("maintenance grant renewed as owner session")
	}
}

type maintenanceIPCNote struct{ uid, token string }

func (*maintenanceIPCNote) Call(_ context.Context, _, _ string, _ any) (json.RawMessage, error) {
	return nil, nil
}

func (r *maintenanceIPCNote) CallForPod(_ context.Context, _, uid, _ string, params any) (json.RawMessage, error) {
	r.uid = uid
	return nil, json.Unmarshal(params.(map[string]json.RawMessage)["paseoMaintenanceGrant"], &r.token)
}

func TestRemotePaseoRepairWaitsForFormerWriter(t *testing.T) {
	ctx := t.Context()
	f := newPaseoFixture(t, paseo.SessionTTL, t.TempDir())
	refs, _ := f.create(t, labWorkerA, "owner-a", "old", "10.1.2.3", f.central)
	deps, pods := f.cs.AppsV1().Deployments(labNamespace), f.cs.CoreV1().Pods(labNamespace)
	if err := deps.Delete(ctx, refs.Deployment, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	old, err := pods.Get(ctx, labWorkerA+"-old", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	old.DeletionTimestamp = &now
	if _, err := pods.Update(ctx, old, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	row, err := f.store.GetContainer(ctx, labWorkerA)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.env.Reconcile(ctx, row); !errors.Is(err, environment.ErrFormerWorkerPodPending) {
		t.Fatalf("repair did not wait for old Pod: %v", err)
	}
	if _, err := deps.Get(ctx, refs.Deployment, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("replacement Deployment created too early: %v", err)
	}
	if err := pods.Delete(ctx, old.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := f.env.Reconcile(ctx, row); err != nil {
		t.Fatal(err)
	}
	dep, err := deps.Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil || dep.Spec.Template.Spec.Containers[0].Image != f.central.Base.Repository+":"+f.central.Base.Tag {
		t.Fatalf("repair did not restore pinned target with Central offline: %v", err)
	}
}
