package k8s

import (
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

var updateGolden = flag.Bool("update", false, "重写 golden 文件")

const goldenPath = "testdata/golden/codex-worker.yaml"

func testSpec() WorkerSpec {
	return WorkerSpec{
		ContainerID: "ctr-golden",
		Name:        "codex-worker-golden",
		Framework:   "codex",
		Namespace:   "agents",
		Image: ImageSpec{
			Repository: "ghcr.io/lorelum/agent-platform/codex-worker",
			Tag:        "baseline-v2.15",
		},
		Resources: ResourceSpec{
			Requests: ResourceValues{CPU: "250m", Memory: "512Mi"},
			Limits:   ResourceValues{CPU: "2", Memory: "4Gi"},
		},
		Config: ConfigProjection{
			ConfigTOML:        "model_provider = \"gateway\"\n",
			ModelCatalogJSON:  `{"models":[]}`,
			PaseoConfigJSON:   `{"hostnames":["localhost"]}`,
			DesiredConfigJSON: `{"revision":1}`,
		},
		SecretRefs: []SecretRef{
			{EnvVar: "CODEX_WS_TOKEN", SecretName: "happy-secrets", Key: "codex-ws-token"},
			{EnvVar: "PASEO_PASSWORD", SecretName: "happy-secrets", Key: "paseo-password"},
		},
	}
}

// marshalBundle golden 序列化（固定顺序：Deployment → Service → ConfigMap →
// PVC workspace/codex/paseo；sigs.k8s.io/yaml 输出键序稳定）。
func marshalBundle(t *testing.T, b *renderedBundle) string {
	t.Helper()
	var sb strings.Builder
	objs := []interface{}{b.Deployment, b.Service, b.ConfigMap, b.PVCs[0], b.PVCs[1], b.PVCs[2]}
	for i, o := range objs {
		p, err := yaml.Marshal(o)
		if err != nil {
			t.Fatalf("marshal golden 对象 %d: %v", i, err)
		}
		if i > 0 {
			sb.WriteString("---\n")
		}
		sb.Write(p)
	}
	return sb.String()
}

// TestRenderGolden 结构对拍 baseline（已解释差异：tag pin 测试值、
// worker 单键 selector、per-worker ConfigMap——issue #81）。
func TestRenderGolden(t *testing.T) {
	bundle, err := renderWorker(testSpec())
	if err != nil {
		t.Fatalf("renderWorker: %v", err)
	}
	got := marshalBundle(t, bundle)
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(goldenPath), 0o755); err != nil {
			t.Fatalf("mkdir golden: %v", err)
		}
		if err := os.WriteFile(goldenPath, []byte(got), 0o644); err != nil {
			t.Fatalf("write golden: %v", err)
		}
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("读 golden（首次请 go test ./internal/k8s/ -run TestRenderGolden -update）: %v", err)
	}
	if got != string(want) {
		t.Errorf("渲染结果与 golden 不一致（-update 重写后人工 diff）：\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

// Exercise the rendered startup script against a persistent home, not string fragments.
func TestCodexConfigInitialization(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX symlink semantics; run on Linux")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	bundle, err := renderWorker(testSpec())
	if err != nil {
		t.Fatal(err)
	}
	script, _, ok := strings.Cut(bundle.Deployment.Spec.Template.Spec.Containers[0].Args[0], "# ws 鉴权 token")
	if !ok {
		t.Fatal("startup initialization boundary missing")
	}
	script = strings.NewReplacer("/root/.codex", "./home", "/root/.paseo", "./paseo", "/etc/codex-config", "./config").Replace(script)
	for _, tc := range []struct{ name, setup, want string }{
		{"first start", "", "baseline"},
		{"legacy link", "ln -s ../config/config.toml home/config.toml", "baseline"},
		{"existing user file", "printf user > home/config.toml", "user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(sh, "-c", `set -eu
mkdir home config
printf baseline > config/config.toml
`+tc.setup+"\n"+script+`
test -f home/config.toml && test ! -L home/config.toml
test "$(cat home/config.toml)" = "$1"
printf user-change > home/config.toml
printf new-baseline > config/config.toml
`+script+`
test ! -L home/config.toml
test "$(cat home/config.toml)" = user-change
test "$(cat config/config.toml)" = new-baseline
`, "startup-test", tc.want)
			cmd.Dir = t.TempDir()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("startup: %v\n%s", err, out)
			}
		})
	}
}

// TestRenderDeterministic double-render 字节一致（issue #81 验证要求）。
func TestRenderDeterministic(t *testing.T) {
	first, err := renderWorker(testSpec())
	if err != nil {
		t.Fatalf("第一次渲染: %v", err)
	}
	second, err := renderWorker(testSpec())
	if err != nil {
		t.Fatalf("第二次渲染: %v", err)
	}
	if marshalBundle(t, first) != marshalBundle(t, second) {
		t.Errorf("两次渲染结果不一致（渲染不确定）")
	}
}

// TestRenderObjectSet 对象集合与命名稳定性。
func TestRenderObjectSet(t *testing.T) {
	spec := testSpec()
	bundle, err := renderWorker(spec)
	if err != nil {
		t.Fatalf("renderWorker: %v", err)
	}
	if bundle.Deployment.Name != "ctr-golden" || bundle.Service.Name != "ctr-golden" {
		t.Errorf("Deployment/Service 命名 = %q/%q，应为 container id", bundle.Deployment.Name, bundle.Service.Name)
	}
	if bundle.ConfigMap.Name != "ctr-golden-config" {
		t.Errorf("ConfigMap 命名 = %q", bundle.ConfigMap.Name)
	}
	wantPVCs := []string{"ctr-golden-workspace", "ctr-golden-codex", "ctr-golden-paseo"}
	if len(bundle.PVCs) != 3 {
		t.Fatalf("PVC 数量 = %d，应为 3", len(bundle.PVCs))
	}
	for i, want := range wantPVCs {
		if bundle.PVCs[i].Name != want {
			t.Errorf("PVC[%d] 命名 = %q，应为 %q", i, bundle.PVCs[i].Name, want)
		}
	}
	refs := bundle.refs(spec.Namespace)
	if refs.Deployment != "ctr-golden" || refs.ConfigMap != "ctr-golden-config" ||
		len(refs.PVCs) != 3 || refs.PVCs[0] != "ctr-golden-workspace" || refs.Namespace != "agents" ||
		refs.Secret != "ctr-golden-ipc" {
		t.Errorf("refs 不符: %+v", refs)
	}
}

// TestRenderSelectors selector 拍板：Deployment/Service 均 worker 单键，
// 与 Pod template labels 匹配；app legacy 只在 Pod template、不进 selector。
func TestRenderSelectors(t *testing.T) {
	bundle, err := renderWorker(testSpec())
	if err != nil {
		t.Fatalf("renderWorker: %v", err)
	}
	dep := bundle.Deployment
	if len(dep.Spec.Selector.MatchLabels) != 1 || dep.Spec.Selector.MatchLabels[LabelWorker] != "ctr-golden" {
		t.Errorf("Deployment selector = %v，应为 worker 单键", dep.Spec.Selector.MatchLabels)
	}
	if _, ok := dep.Spec.Selector.MatchLabels[LabelAppLegacy]; ok {
		t.Errorf("Deployment selector 含 app 键（普通标签不得进 selector）")
	}
	for k, v := range dep.Spec.Selector.MatchLabels {
		if dep.Spec.Template.Labels[k] != v {
			t.Errorf("Pod labels 缺少 selector 键 %s（selector 不匹配）", k)
		}
	}
	if dep.Spec.Template.Labels[LabelAppLegacy] != AppLegacyCodex {
		t.Errorf("Pod template 缺少 app=%s 保留标签", AppLegacyCodex)
	}
	svc := bundle.Service
	if len(svc.Spec.Selector) != 1 || svc.Spec.Selector[LabelWorker] != "ctr-golden" {
		t.Errorf("Service selector = %v，应为 worker 单键", svc.Spec.Selector)
	}
}

// TestRenderLabels 统一标签四键覆盖全部对象。
func TestRenderLabels(t *testing.T) {
	bundle, err := renderWorker(testSpec())
	if err != nil {
		t.Fatalf("renderWorker: %v", err)
	}
	want := map[string]string{
		LabelManagedBy:   ManagedByValue,
		LabelContainerID: "ctr-golden",
		LabelFramework:   "codex",
		LabelWorker:      "ctr-golden",
	}
	objs := []struct {
		what   string
		labels map[string]string
	}{
		{"deployment", bundle.Deployment.Labels},
		{"pod template", bundle.Deployment.Spec.Template.Labels},
		{"service", bundle.Service.Labels},
		{"configmap", bundle.ConfigMap.Labels},
		{"pvc[0]", bundle.PVCs[0].Labels},
		{"pvc[1]", bundle.PVCs[1].Labels},
		{"pvc[2]", bundle.PVCs[2].Labels},
	}
	for _, o := range objs {
		for k, v := range want {
			if o.labels[k] != v {
				t.Errorf("%s 标签 %s=%q，应为 %q", o.what, k, o.labels[k], v)
			}
		}
	}
}

// TestRenderBaselineContract baseline 运行契约：tag 拼接、探针时序、
// /healthz 端口、Unconfined 安全上下文、启动脚本关键行、端口、卷挂载。
func TestRenderBaselineContract(t *testing.T) {
	bundle, err := renderWorker(testSpec())
	if err != nil {
		t.Fatalf("renderWorker: %v", err)
	}
	c := bundle.Deployment.Spec.Template.Spec.Containers[0]
	wantImage := "ghcr.io/lorelum/agent-platform/codex-worker:baseline-v2.15"
	if c.Image != wantImage {
		t.Errorf("image = %q，应为 %q", c.Image, wantImage)
	}
	// Recreate（#91）：单副本 + 3 块 RWO PVC，RollingUpdate 双 Pod 抢占死锁。
	if bundle.Deployment.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Errorf("strategy = %q，应为 Recreate", bundle.Deployment.Spec.Strategy.Type)
	}
	if c.SecurityContext == nil ||
		c.SecurityContext.SeccompProfile.Type != "Unconfined" ||
		c.SecurityContext.AppArmorProfile.Type != "Unconfined" {
		t.Errorf("securityContext 不符（bwrap 沙箱需要双 Unconfined）: %+v", c.SecurityContext)
	}
	rp := c.ReadinessProbe
	if rp == nil || rp.HTTPGet == nil || rp.HTTPGet.Path != "/healthz" || rp.HTTPGet.Port.IntValue() != 4500 ||
		rp.InitialDelaySeconds != 15 || rp.PeriodSeconds != 15 {
		t.Errorf("readinessProbe 不符（/healthz:4500 15/15）: %+v", rp)
	}
	lp := c.LivenessProbe
	if lp == nil || lp.HTTPGet == nil || lp.HTTPGet.Path != "/healthz" || lp.HTTPGet.Port.IntValue() != 4500 ||
		lp.InitialDelaySeconds != 30 || lp.PeriodSeconds != 30 {
		t.Errorf("livenessProbe 不符（/healthz:4500 30/30）: %+v", lp)
	}
	script := c.Args[0]
	for _, frag := range []string{
		"CODEX_WS_TOKEN",
		"> /run/codex-ws-token",
		"PASEOCFG=/etc/codex-config/paseo-config.json",
		"exec supervisord -n -c /etc/supervisor/supervisord.conf",
	} {
		if !strings.Contains(script, frag) {
			t.Errorf("启动脚本缺少关键片段 %q", frag)
		}
	}
	if len(c.Ports) != 3 || c.Ports[0].ContainerPort != 4500 || c.Ports[1].ContainerPort != 6767 || c.Ports[2].ContainerPort != 4600 {
		t.Errorf("container ports 不符（4500/6767/4600）: %+v", c.Ports)
	}
	if rq := c.Resources.Requests; rq.Cpu().String() != "250m" || rq.Memory().String() != "512Mi" {
		t.Errorf("resources.requests 不符: %v", rq)
	}
	if lm := c.Resources.Limits; lm.Cpu().String() != "2" || lm.Memory().String() != "4Gi" {
		t.Errorf("resources.limits 不符: %v", lm)
	}
	vols := bundle.Deployment.Spec.Template.Spec.Volumes
	if len(vols) != 5 {
		t.Fatalf("volumes 数量 = %d，应为 5（3 PVC + configMap + ipc secret）", len(vols))
	}
	for _, v := range vols {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == "" {
			t.Errorf("volume %s 缺少 claimName", v.Name)
		}
		if v.ConfigMap != nil && v.ConfigMap.Name != "ctr-golden-config" {
			t.Errorf("configMap 卷引用 = %q", v.ConfigMap.Name)
		}
	}
	// owned ipc Secret 卷：目录投影（非 subPath），名字确定性派生。
	var ipcVol *corev1.Volume
	for i := range vols {
		if vols[i].Secret != nil {
			v := vols[i]
			ipcVol = &v
		}
	}
	if ipcVol == nil || ipcVol.Secret.SecretName != "ctr-golden-ipc" ||
		ipcVol.Secret.Items != nil || len(ipcVol.Secret.Items) != 0 {
		t.Errorf("ipc secret 卷不符（应目录投影 <id>-ipc，无 items）: %+v", ipcVol)
	}
	// PVC 容量固定。
	for i, want := range []string{"20Gi", "1Gi", "1Gi"} {
		got := bundle.PVCs[i].Spec.Resources.Requests.Storage().String()
		if got != want {
			t.Errorf("PVC[%d] capacity = %q，应为 %q", i, got, want)
		}
	}
	// Service 端口（ws/paseo/ipc 命名；4600 随 IPC 监听者加入——#87）。
	ports := bundle.Service.Spec.Ports
	if len(ports) != 3 || ports[0].Name != "ws" || ports[0].Port != 4500 ||
		ports[1].Name != "paseo" || ports[1].Port != 6767 ||
		ports[2].Name != "ipc" || ports[2].Port != 4600 {
		t.Errorf("Service ports 不符: %+v", ports)
	}
}

// TestRenderSecretRefs Secret 只以 secretKeyRef 引用出现，无明文字段。
func TestRenderSecretRefs(t *testing.T) {
	bundle, err := renderWorker(testSpec())
	if err != nil {
		t.Fatalf("renderWorker: %v", err)
	}
	env := bundle.Deployment.Spec.Template.Spec.Containers[0].Env
	if len(env) != 3 {
		t.Fatalf("env 数量 = %d，应为 3（IPC_TOKEN_FILE + 2 个 secretKeyRef）", len(env))
	}
	// 静态 env：IPC token 文件路径（值不是密钥——路径公开）。
	if env[0].Name != "IPC_TOKEN_FILE" || env[0].Value != "/etc/ipc/token" || env[0].ValueFrom != nil {
		t.Errorf("env[0] 不符（IPC_TOKEN_FILE 路径）: %+v", env[0])
	}
	for i, want := range []struct{ envVar, name, key string }{
		{"CODEX_WS_TOKEN", "happy-secrets", "codex-ws-token"},
		{"PASEO_PASSWORD", "happy-secrets", "paseo-password"},
	} {
		e := env[i+1]
		if e.Name != want.envVar || e.ValueFrom == nil || e.ValueFrom.SecretKeyRef == nil ||
			e.ValueFrom.SecretKeyRef.Name != want.name || e.ValueFrom.SecretKeyRef.Key != want.key {
			t.Errorf("env[%d] 不符: %+v", i, e)
		}
		if e.Value != "" {
			t.Errorf("env[%d] 携带明文值（红线）", i)
		}
	}
	// 序列化产物不含 Secret 值语义：ConfigMap data 与 env 均无 value 字段。
	out := marshalBundle(t, bundle)
	if strings.Contains(out, "stringData") {
		t.Errorf("渲染产物出现 stringData（Secret 明文形态）")
	}
}

// TestRenderConfigMapKeys 四键固定 + 原样透传。
func TestRenderConfigMapKeys(t *testing.T) {
	spec := testSpec()
	bundle, err := renderWorker(spec)
	if err != nil {
		t.Fatalf("renderWorker: %v", err)
	}
	data := bundle.ConfigMap.Data
	if len(data) != 4 {
		t.Fatalf("ConfigMap keys = %v，应为四键", data)
	}
	if data[CMKeyConfigTOML] != spec.Config.ConfigTOML ||
		data[CMKeyModelCatalogJSON] != spec.Config.ModelCatalogJSON ||
		data[CMKeyPaseoConfigJSON] != spec.Config.PaseoConfigJSON ||
		data[CMKeyDesiredConfigJSON] != spec.Config.DesiredConfigJSON {
		t.Errorf("ConfigMap data 未原样透传: %+v", data)
	}
}

// TestRenderRegistryPortRepository registry host:port 形态合法（':' 在最后
// 一个 '/' 之前，不是 tag——review #82 F4 的正向边界）。
func TestRenderRegistryPortRepository(t *testing.T) {
	spec := testSpec()
	spec.Image.Repository = "registry.internal:5000/agent-platform/codex-worker"
	if _, err := renderWorker(spec); err != nil {
		t.Fatalf("registry:5000 形态应合法: %v", err)
	}
}

// TestRenderInvalidSpec 渲染入口校验矩阵（fail-closed，不等 k8s API 拒绝）。
func TestRenderInvalidSpec(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*WorkerSpec)
	}{
		{"空 container id", func(s *WorkerSpec) { s.ContainerID = "" }},
		{"container id 数字开头", func(s *WorkerSpec) { s.ContainerID = "1ctr" }},
		{"container id 大写", func(s *WorkerSpec) { s.ContainerID = "Ctr-1" }},
		{"container id 下划线", func(s *WorkerSpec) { s.ContainerID = "ctr_1" }},
		{"container id 超长", func(s *WorkerSpec) { s.ContainerID = strings.Repeat("c", 64) }},
		{"container id 连字符结尾", func(s *WorkerSpec) { s.ContainerID = "ctr-" }},
		{"空 name", func(s *WorkerSpec) { s.Name = "" }},
		{"空 namespace", func(s *WorkerSpec) { s.Namespace = "" }},
		{"namespace 非法", func(s *WorkerSpec) { s.Namespace = "Agents" }},
		{"未知 framework", func(s *WorkerSpec) { s.Framework = "opencode" }},
		{"空 repository", func(s *WorkerSpec) { s.Image.Repository = "" }},
		{"repository 带 digest 分隔", func(s *WorkerSpec) { s.Image.Repository = "repo/x@sha256:abc" }},
		{"repository 夹带 tag", func(s *WorkerSpec) { s.Image.Repository = "ghcr.io/lorelum/codex-worker:baseline-v1.7" }},
		{"无路径 repository 夹带 tag", func(s *WorkerSpec) { s.Image.Repository = "codex-worker:latest" }},
		{"digest pin 形态（已退役）", func(s *WorkerSpec) { s.Image.Tag = "sha256:" + strings.Repeat("a1", 32) }},
		{"latest tag", func(s *WorkerSpec) { s.Image.Tag = "latest" }},
		{"空 tag", func(s *WorkerSpec) { s.Image.Tag = "" }},
		{"缺次版本号", func(s *WorkerSpec) { s.Image.Tag = "baseline-v2" }},
		{"缺 baseline 前缀", func(s *WorkerSpec) { s.Image.Tag = "v2.15" }},
		{"大写 V 前缀", func(s *WorkerSpec) { s.Image.Tag = "baseline-V2.15" }},
		{"tag 带后缀", func(s *WorkerSpec) { s.Image.Tag = "baseline-v2.15-beta" }},
		{"非法 cpu quantity", func(s *WorkerSpec) { s.Resources.Requests.CPU = "fast" }},
		{"非法 memory quantity", func(s *WorkerSpec) { s.Resources.Limits.Memory = "4GB内存" }},
		{"空 cpu quantity", func(s *WorkerSpec) { s.Resources.Requests.CPU = "" }},
		{"secret env 名非法", func(s *WorkerSpec) { s.SecretRefs[0].EnvVar = "1BAD" }},
		{"secret env 重复", func(s *WorkerSpec) { s.SecretRefs[1].EnvVar = "CODEX_WS_TOKEN" }},
		{"secret 名为空", func(s *WorkerSpec) { s.SecretRefs[0].SecretName = "" }},
		{"secret key 为空", func(s *WorkerSpec) { s.SecretRefs[0].Key = "" }},
		{"secret 名带冒号", func(s *WorkerSpec) { s.SecretRefs[0].SecretName = "happy-secrets:evil" }},
		{"secret 名非法字符", func(s *WorkerSpec) { s.SecretRefs[0].SecretName = "Happy_Secrets" }},
		{"secret key 含空格", func(s *WorkerSpec) { s.SecretRefs[0].Key = "bad key" }},
		{"catalog JSON 非法", func(s *WorkerSpec) { s.Config.ModelCatalogJSON = "{broken" }},
		{"desired config JSON 非法", func(s *WorkerSpec) { s.Config.DesiredConfigJSON = "{broken" }},
	}
	for _, tc := range cases {
		spec := testSpec()
		tc.mut(&spec)
		if _, err := renderWorker(spec); err == nil {
			t.Errorf("%s：期望 ErrInvalidSpec/ErrUnsupportedFramework，实际成功", tc.name)
		}
	}
}

// TestRenderEmptyConfigAllowed 空配置合法（ConfigMap 四键恒存在，值为空串）。
func TestRenderEmptyConfigAllowed(t *testing.T) {
	spec := testSpec()
	spec.Config = ConfigProjection{}
	bundle, err := renderWorker(spec)
	if err != nil {
		t.Fatalf("空 config 应可渲染: %v", err)
	}
	if len(bundle.ConfigMap.Data) != 4 {
		t.Errorf("空 config 时 ConfigMap keys = %v，四键应恒存在", bundle.ConfigMap.Data)
	}
}

func TestDefaultConfigProjectionIsPopulated(t *testing.T) {
	projection := DefaultConfigProjection()
	var catalog struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(projection.ModelCatalogJSON), &catalog); err != nil {
		t.Fatal(err)
	}
	if len(catalog.Models) != 1 || catalog.Models[0].Slug != "deepseek/deepseek-v4-flash" ||
		!strings.Contains(projection.ConfigTOML, `model = "`+catalog.Models[0].Slug+`"`) {
		t.Fatal("default catalog must contain only the TOML default model")
	}
	for name, embedded := range map[string]string{"codex-config.toml": projection.ConfigTOML, "model-catalog.json": projection.ModelCatalogJSON} {
		baseline, err := os.ReadFile(filepath.Join("../../deploy/baseline/config", name))
		if err != nil {
			t.Fatal(err)
		}
		if string(baseline) != embedded {
			t.Fatalf("baseline/embed drift: %s", name)
		}
	}
	if projection.ConfigTOML == "" || projection.ModelCatalogJSON == "" || projection.PaseoConfigJSON == "" || projection.DesiredConfigJSON == "" {
		t.Fatalf("default projection has empty field: %+v", projection)
	}
	if !strings.Contains(projection.ConfigTOML, "http://gateway:8080/v1") || !json.Valid([]byte(projection.PaseoConfigJSON)) {
		t.Fatal("embedded defaults are not aligned with expected baseline shape")
	}
}

// —— #117 replicas 期望注入 ——

// TestRenderReplicasNilUntouched nil（默认供给/wake 重供给路径不显式设置）→
// 保持模板默认 1（模板硬编码 replicas: 1，golden 零漂移）。
func TestRenderReplicasNilUntouched(t *testing.T) {
	spec := testSpec() // Replicas nil
	if spec.Replicas != nil {
		t.Fatal("testSpec 前置：Replicas 应为 nil")
	}
	bundle, err := renderWorker(spec)
	if err != nil {
		t.Fatalf("renderWorker: %v", err)
	}
	if got := bundle.Deployment.Spec.Replicas; got == nil || *got != 1 {
		t.Fatalf("nil Replicas 应保持模板默认 1，got %v", got)
	}
}

// TestRenderReplicasInjected 显式设置必须生效（released⇒0 / 其余⇒1 由
// lifecycle.workerSpec 推导，此处只验渲染层忠实传递）。
func TestRenderReplicasInjected(t *testing.T) {
	for _, want := range []int32{0, 1, 2} {
		spec := testSpec()
		spec.Replicas = &want
		bundle, err := renderWorker(spec)
		if err != nil {
			t.Fatalf("renderWorker(replicas=%d): %v", want, err)
		}
		got := bundle.Deployment.Spec.Replicas
		if got == nil || *got != want {
			t.Fatalf("replicas=%d 注入失败，got %v", want, got)
		}
	}
}
