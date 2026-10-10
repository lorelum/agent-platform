//go:build clusterit

// 集群集成测试（#243 验收项）：在一次性命名空间（PSA baseline）里，用 CP 渲染形态的 Pod
// 验证 collector 的安全上下文。需要真实集群与 kubectl，仅在 -tags clusterit 且
// AP_EXEC_CLUSTER_IT=1 时运行：
//
//	AP_EXEC_CLUSTER_IT=1 go test -tags clusterit -run TestClusterCollector -v -timeout 15m ./internal/execpod
//
// 规模有界：每个 Pod 40 个 sleep 进程。命名空间名固定前缀 ap-exec-it-，测完删除；
// 不触碰其它命名空间。
package execpod

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/lorelum/agent-platform/internal/execproto"
)

const (
	itImage   = "busybox:1.37"
	itTaskUID = 1000
	itProcs   = 40
)

// collectorVariant 描述 collector 容器的安全上下文；spec 形态即 ADR 0020 决策 5。
type collectorVariant struct {
	name string
	uid  int64
	caps []corev1.Capability
}

func podFor(v collectorVariant, ns string) *corev1.Pod {
	base := func() *corev1.SecurityContext {
		return &corev1.SecurityContext{
			AllowPrivilegeEscalation: new(false),
			ReadOnlyRootFilesystem:   new(true),
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		}
	}
	nonRoot := func(uid int64) *corev1.SecurityContext {
		sc := base()
		sc.RunAsUser, sc.RunAsNonRoot = new(uid), new(true)
		return sc
	}
	collectorSC := base()
	collectorSC.RunAsUser = new(v.uid)
	collectorSC.Capabilities.Add = v.caps
	if v.uid != 0 {
		collectorSC.RunAsNonRoot = new(true)
	}

	// 先起 itProcs 个后台进程，最后写 ready 文件（readinessProbe 依据它）。
	script := fmt.Sprintf(`i=0; while [ $i -lt %d ]; do sleep 600 & i=$((i+1)); done
mkdir -p /work/workspace/candidate
echo visible > /work/workspace/candidate/visible
echo TOP > /work/workspace/candidate/secret; chmod 000 /work/workspace/candidate/secret
touch /work/ready; wait`, itProcs)

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: v.name, Namespace: ns},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			ShareProcessNamespace:        new(true),
			AutomountServiceAccountToken: new(false),
			Volumes: []corev1.Volume{
				{Name: "work", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: new(resource.MustParse("64Mi"))}}},
				{Name: "bin", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "key", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "exec-key"}}},
			},
			// loader 只是把 CP 二进制交给 emptyDir 的通道（集成测试用；生产里 collector 来自 CP 镜像）。
			InitContainers: []corev1.Container{{
				Name: "loader", Image: itImage, SecurityContext: nonRoot(itTaskUID),
				Command:      []string{"sh", "-c", "until [ -e /bin-vol/ready ]; do sleep 0.5; done"},
				VolumeMounts: []corev1.VolumeMount{{Name: "bin", MountPath: "/bin-vol"}},
			}},
			Containers: []corev1.Container{
				{
					Name: "task", Image: itImage, SecurityContext: nonRoot(itTaskUID),
					Command:        []string{"sh", "-c", script},
					VolumeMounts:   []corev1.VolumeMount{{Name: "work", MountPath: "/work"}},
					ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"test", "-e", "/work/ready"}}}, PeriodSeconds: 1},
				},
				{
					Name: "collector", Image: itImage, SecurityContext: collectorSC,
					Command: []string{"/bin-vol/cp", "collector"},
					Env: []corev1.EnvVar{
						{Name: EnvKeyFile, Value: "/etc/ap-exec/key"},
						{Name: EnvRoot, Value: "/work"},
						{Name: EnvTaskUID, Value: fmt.Sprint(itTaskUID)},
						{Name: EnvCollectDirs, Value: "workspace/candidate"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "work", MountPath: "/work", ReadOnly: true},
						{Name: "bin", MountPath: "/bin-vol", ReadOnly: true},
						{Name: "key", MountPath: "/etc/ap-exec", ReadOnly: true},
					},
				},
			},
		},
	}
}

func TestClusterCollector(t *testing.T) {
	if os.Getenv("AP_EXEC_CLUSTER_IT") != "1" {
		t.Skip("set AP_EXEC_CLUSTER_IT=1 to run against a real cluster")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(), nil).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	kc, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	httpc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}

	bin := buildCP(t)

	ns := fmt.Sprintf("ap-exec-it-%06d", rand.IntN(1_000_000))
	_, err = kc.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   ns,
		Labels: map[string]string{"pod-security.kubernetes.io/enforce": "baseline", "pod-security.kubernetes.io/enforce-version": "latest"},
	}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = kc.CoreV1().Namespaces().Delete(context.Background(), ns, metav1.DeleteOptions{})
	})
	if _, err := kc.CoreV1().ResourceQuotas(ns).Create(ctx, &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "bound"},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("4")}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	key := bytes.Repeat([]byte("k"), 40)
	if _, err := kc.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "exec-key"}, Data: map[string][]byte{"key": key},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	variants := []collectorVariant{
		{"spec", 0, []corev1.Capability{"KILL", "DAC_OVERRIDE"}},
		{"no-dac", 0, []corev1.Capability{"KILL"}},
		{"nonroot-kill", 2000, []corev1.Capability{"KILL"}},
	}
	clients := map[string]*execproto.Client{}
	for _, v := range variants {
		if _, err := kc.CoreV1().Pods(ns).Create(ctx, podFor(v, ns), metav1.CreateOptions{}); err != nil {
			t.Fatalf("PSA baseline rejected pod %s: %v", v.name, err)
		}
		waitFor(t, ctx, v.name+" loader running", func() bool {
			p, _ := kc.CoreV1().Pods(ns).Get(ctx, v.name, metav1.GetOptions{})
			return p != nil && len(p.Status.InitContainerStatuses) > 0 && p.Status.InitContainerStatuses[0].State.Running != nil
		})
		upload(t, ctx, ns, v.name, bin)
		waitFor(t, ctx, v.name+" task ready", func() bool {
			p, _ := kc.CoreV1().Pods(ns).Get(ctx, v.name, metav1.GetOptions{})
			if p == nil {
				return false
			}
			for _, s := range p.Status.ContainerStatuses {
				if s.Name == "task" && s.Ready {
					return true
				}
			}
			return false
		})
		clients[v.name] = &execproto.Client{
			BaseURL: fmt.Sprintf("%s/api/v1/namespaces/%s/pods/%s:9001/proxy", strings.TrimRight(cfg.Host, "/"), ns, v.name),
			HTTP:    httpc, Key: key,
		}
	}

	t.Run("spec: stops every task process and reads chmod 000", func(t *testing.T) {
		c := clients["spec"]
		_, err := c.Collect(ctx)
		wantStatus(t, err, http.StatusConflict, execproto.CodeProcessesAlive)

		stop, err := c.Stop(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if stop.Killed < itProcs || len(stop.Remaining) != 0 {
			t.Fatalf("stop = %+v, want >= %d killed, none remaining", stop, itProcs)
		}
		waitFor(t, ctx, "task container terminated by SIGKILL", func() bool {
			p, _ := kc.CoreV1().Pods(ns).Get(ctx, "spec", metav1.GetOptions{})
			if p == nil {
				return false
			}
			for _, s := range p.Status.ContainerStatuses {
				if s.Name == "task" && s.State.Terminated != nil {
					return s.State.Terminated.ExitCode == 137
				}
			}
			return false
		})
		resp, err := c.Collect(ctx)
		if err != nil {
			t.Fatalf("collect after stop: %v", err)
		}
		data, err := c.Bundle(ctx, resp)
		if err != nil {
			t.Fatal(err)
		}
		files, _ := readBundle(t, data)
		if files["workspace/candidate/secret"] != "TOP\n" || files["workspace/candidate/visible"] != "visible\n" {
			t.Fatalf("bundle files = %v", files)
		}
	})

	t.Run("no DAC_OVERRIDE: chmod 000 file rejects collect", func(t *testing.T) {
		c := clients["no-dac"]
		if _, err := c.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		_, err := c.Collect(ctx)
		wantStatus(t, err, 422, execproto.CodeUnreadable)
	})

	t.Run("non-root + KILL cannot stop", func(t *testing.T) {
		c := clients["nonroot-kill"]
		stop, err := c.Stop(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if stop.Killed != 0 || len(stop.Remaining) == 0 {
			t.Fatalf("stop = %+v, want killed=0 and survivors", stop)
		}
		_, err = c.Collect(ctx)
		wantStatus(t, err, http.StatusConflict, execproto.CodeProcessesAlive)
	})
}

func buildCP(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "cp")
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", out, "./cmd/control-plane")
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
	return out
}

func upload(t *testing.T, ctx context.Context, ns, pod, bin string) {
	t.Helper()
	f, err := os.Open(bin)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.CommandContext(ctx, "kubectl", "exec", "-i", "-n", ns, pod, "-c", "loader", "--",
		"sh", "-c", "cat > /bin-vol/cp && chmod 755 /bin-vol/cp && touch /bin-vol/ready")
	cmd.Stdin = f
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("upload to %s: %v\n%s", pod, err, b)
	}
}

func waitFor(t *testing.T, ctx context.Context, what string, ok func() bool) {
	t.Helper()
	for {
		if ok() {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", what)
		case <-time.After(time.Second):
		}
	}
}
