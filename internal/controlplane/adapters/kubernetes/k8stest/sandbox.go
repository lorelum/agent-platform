package k8stest

import (
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest/sandboxpki"
	"github.com/lorelum/agent-platform/internal/sandboxdaemon"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

// NewSandboxRuntime simulates only kubelet startup and Secret projection.
// Each Pod has its own loopback IP and serves the real daemon on the same port.
func NewSandboxRuntime(t *testing.T) *k8s.SandboxAdapter {
	t.Helper()
	ca, client := sandboxpki.TrustSecrets(t, "agents", false, 48*time.Hour, 48*time.Hour, 48*time.Hour)
	cs := fake.NewSimpleClientset(ca, client)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	port := ln.Addr().(*net.TCPAddr).Port
	a, err := k8s.NewSandboxAdapterWithClientset(cs, "agents", "ap-sandbox", port)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ConfigureSandboxTLS(t.Context(), k8s.SandboxTLSRefs{ServerCASecret: ca.Name, ClientSecret: client.Name}); err != nil {
		t.Fatal(err)
	}
	cs.PrependReactor("create", "secrets", func(action kt.Action) (bool, runtime.Object, error) {
		sec := action.(kt.CreateAction).GetObject().(*corev1.Secret)
		sec.UID = types.UID(sec.Name)
		return false, nil, nil
	})
	count := 0
	cs.PrependReactor("create", "pods", func(action kt.Action) (bool, runtime.Object, error) {
		pod := action.(kt.CreateAction).GetObject().(*corev1.Pod)
		id := pod.Labels[k8s.LabelSandboxID]
		obj, err := cs.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), pod.Namespace, k8s.SandboxSecretName(id))
		if err != nil {
			return true, nil, err
		}
		count++
		listener := ln
		if count > 1 {
			listener, err = net.Listen("tcp4", fmt.Sprintf("127.0.0.%d:%d", count, port))
			if err != nil {
				return true, nil, err
			}
			t.Cleanup(func() { listener.Close() })
		}
		pod.UID = types.UID(pod.Name)
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: listener.Addr().(*net.TCPAddr).IP.String()}
		if err := startSandboxDaemon(t, listener, pod, obj.(*corev1.Secret)); err != nil {
			return true, nil, err
		}
		return false, nil, nil
	})
	return a
}

func startSandboxDaemon(t *testing.T, ln net.Listener, pod *corev1.Pod, sec *corev1.Secret) error {
	tlsDir := t.TempDir()
	for _, key := range []string{daemonv1.TLSCertFile, daemonv1.TLSKeyFile, daemonv1.TLSClientCAFile} {
		if err := os.WriteFile(filepath.Join(tlsDir, key), sec.Data[key], 0600); err != nil {
			return err
		}
	}
	env := map[string]string{}
	for _, e := range pod.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	deadline, err := time.Parse(time.RFC3339, env[daemonv1.EnvDeadlineAt])
	if err != nil {
		return err
	}
	idle, err := strconv.Atoi(env[daemonv1.EnvIdleTimeoutSeconds])
	if err != nil {
		return err
	}
	root := t.TempDir()
	layout := sandboxdaemon.NewLayout(root, t.TempDir())
	if err := layout.CheckStartup(); err != nil {
		return err
	}
	sm, err := sandboxdaemon.NewStateMachine(sandboxdaemon.StateConfig{
		SandboxID: env[daemonv1.EnvSandboxID], PodUID: string(pod.UID),
		DeadlineAt: deadline, IdleTimeout: time.Duration(idle) * time.Second,
	})
	if err != nil {
		return err
	}
	srv, err := sandboxdaemon.NewServer(sandboxdaemon.ServerConfig{ListenAddr: ln.Addr().String(), TLSDir: tlsDir, State: sm, Layout: layout})
	if err != nil {
		return err
	}
	server := srv.HTTPServer()
	t.Cleanup(func() { server.Close() })
	go func() { _ = server.Serve(tls.NewListener(ln, server.TLSConfig)) }()
	return nil
}
