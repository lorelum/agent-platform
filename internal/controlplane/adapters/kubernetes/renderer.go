package k8s

import (
	"bytes"
	"embed"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"regexp"
	"text/template"

	"github.com/lorelum/agent-platform/internal/controlplane/native/omp"
	"github.com/lorelum/agent-platform/internal/controlplane/native/paseo"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"
)

//go:embed templates/*.yaml
var templateFS embed.FS

var (
	// Service 名（= container ID）受最严约束：DNS-1035 label（字母开头）。
	// Deployment/ConfigMap/PVC 名义上允许更宽的 DNS-1123 subdomain，但对象
	// 命名共用 container ID，按最严标准统一校验，避免 k8s API 侧拒绝。
	dns1035LabelRe = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)
	dns1123LabelRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	// Secret 名（DNS-1123 subdomain，允许 '.' 分段）与 Secret key（[-._a-zA-Z0-9]）。
	dns1123SubdomainRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	secretKeyRe        = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)
	envVarNameRe       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

const (
	maxIDLen  = 63 // DNS-1035 label 上限（Service 名约束）
	maxNameLn = 256

	pvcWorkspaceStorage = "20Gi"
	pvcCodexStorage     = "1Gi"
	pvcPaseoStorage     = "1Gi"
	pvcOMPStateStorage  = "5Gi"
)

// ConfigMap data 固定键（issue #81 拍板；前三个保持 baseline 挂载/启动
// 脚本契约，desired-config.json 整体存放 L3 desired config）。
const (
	CMKeyConfigTOML        = "config.toml"
	CMKeyModelCatalogJSON  = "model-catalog.json"
	CMKeyPaseoConfigJSON   = "paseo-config.json"
	CMKeyDesiredConfigJSON = "desired-config.json"

	// CMKeyOMPConfigYML is the OMP config.yml projected together with the
	// instance-owned models.yml Secret into /etc/omp-config.
	CMKeyOMPConfigYML = "config.yml"
)

// renderedBundle 渲染产物（包私有：client-go 类型不出包边界）。
type renderedBundle struct {
	Deployment appsv1.Deployment
	Service    corev1.Service
	ConfigMap  corev1.ConfigMap
	PVCs       []corev1.PersistentVolumeClaim
}

func (b *renderedBundle) refs(namespace string) environment.ObjectRefs {
	pvcs := make([]string, len(b.PVCs))
	for i, p := range b.PVCs {
		pvcs[i] = p.Name
	}
	return environment.ObjectRefs{
		Namespace:            namespace,
		ContainerID:          b.Deployment.Labels[LabelContainerID],
		Deployment:           b.Deployment.Name,
		Service:              b.Service.Name,
		ConfigMap:            b.ConfigMap.Name,
		PVCs:                 pvcs,
		VolumeClaims:         volumeClaims(b.Deployment.Spec.Template.Spec.Volumes),
		IdentitySecret:       environment.PaseoIdentitySecretName(b.Deployment.Labels[LabelContainerID]),
		Secret:               environment.IPCSecretName(b.Deployment.Labels[LabelContainerID]),
		StorageLayoutVersion: b.Deployment.Annotations[AnnotationStorageLayoutVersion],
	}
}

type pvcDef struct{ role, suffix, storage string }

var reservedKubernetesVolumes = map[string]struct{}{
	"workspace":         {},
	"paseo-home":        {},
	"worker-content":    {},
	"mcp-input":         {},
	"mcp-native":        {},
	ompConfigVolume:     {},
	"codex-config":      {},
	"ipc-token":         {},
	paseoIdentityVolume: {},
	"github-auth":       {},
	"lark-app":          {},
	bridgeVolume:        {},
}

var reservedKubernetesMountPaths = map[string]struct{}{
	"/workspace":                     {},
	"/root/.paseo":                   {},
	"/var/lib/worker-content":        {},
	"/etc/platform-mcp":              {},
	"/run/platform-mcp":              {},
	"/etc/omp-config":                {},
	"/etc/codex-config":              {},
	"/etc/ipc":                       {},
	paseo.IdentityPath:               {},
	"/var/run/agent-platform/github": {},
	"/etc/platform-lark":             {},
	bridgeTLSDir:                     {},
	ompCustomRunnerPath:              {},
}

var _ = mustValidateDefaultManifestForKubernetes()

func mustValidateDefaultManifestForKubernetes() struct{} {
	if err := validateManifestForKubernetes(residentagents.Default()); err != nil {
		panic("k8s: invalid default resident agents manifest: " + err.Error())
	}
	return struct{}{}
}

func validateManifestForKubernetes(manifest residentagents.Manifest) error {
	for _, agent := range manifest.Agents() {
		if _, reserved := reservedKubernetesVolumes[agent.Delivery.VolumeName]; reserved {
			return fmt.Errorf("%w: agent %q program volume %q conflicts with reserved volume", environment.ErrInvalidSpec, agent.ID, agent.Delivery.VolumeName)
		}
		if _, reserved := reservedKubernetesMountPaths[agent.Delivery.MountPath]; reserved {
			return fmt.Errorf("%w: agent %q program mount %q conflicts with reserved mount path", environment.ErrInvalidSpec, agent.ID, agent.Delivery.MountPath)
		}
		if sv := agent.StateVolume; sv != nil {
			if _, reserved := reservedKubernetesVolumes[sv.Role]; reserved {
				return fmt.Errorf("%w: agent %q state volume %q conflicts with reserved volume", environment.ErrInvalidSpec, agent.ID, sv.Role)
			}
			if _, reserved := reservedKubernetesMountPaths[sv.MountPath]; reserved {
				return fmt.Errorf("%w: agent %q state mount %q conflicts with reserved mount path", environment.ErrInvalidSpec, agent.ID, sv.MountPath)
			}
			qty, err := resource.ParseQuantity(sv.DefaultStorage)
			if err != nil || qty.Sign() <= 0 {
				return fmt.Errorf("%w: agent %q state volume storage %q is not a positive Kubernetes quantity", environment.ErrInvalidSpec, agent.ID, sv.DefaultStorage)
			}
		}
	}
	return nil
}

func effectiveStorageLayout(spec environment.WorkerSpec) (string, error) {
	version := spec.StorageLayoutVersion
	if spec.ExistingRefs != nil {
		if err := environment.ValidateStorageLayoutVersion(spec.ExistingRefs.StorageLayoutVersion); err != nil {
			return "", err
		}
		if version != "" && version != spec.ExistingRefs.StorageLayoutVersion {
			return "", fmt.Errorf("%w: storage layout version mismatch (%q vs %q)", environment.ErrSpecDrift, version, spec.ExistingRefs.StorageLayoutVersion)
		}
		version = spec.ExistingRefs.StorageLayoutVersion
	}
	if err := environment.ValidateStorageLayoutVersion(version); err != nil {
		return "", err
	}
	return version, nil
}

// selectedPVCsWith preserves the exact legacy PVC order (workspace, codex-home,
// paseo-home, omp-state, additional manifest agents, worker-content). Layout v2
// omits paseo-home while preserving the remaining order.
func selectedPVCsWith(manifest residentagents.Manifest, spec environment.WorkerSpec) []pvcDef {
	defs := []pvcDef{
		{"workspace", "-workspace", pvcWorkspaceStorage},
	}
	if codex, ok := manifest.Lookup("codex"); ok && codex.StateVolume != nil {
		if _, selected := spec.AgentImages[codex.ID]; selected {
			defs = append(defs, pvcDef{codex.StateVolume.Role, codex.StateVolume.ClaimSuffix, codex.StateVolume.DefaultStorage})
		}
	}
	if layoutVersion, _ := effectiveStorageLayout(spec); layoutVersion != environment.StorageLayoutV2 {
		defs = append(defs, pvcDef{"paseo-home", "-paseo", pvcPaseoStorage})
	}
	for _, agent := range manifest.Agents() {
		if agent.ID == "codex" || agent.StateVolume == nil {
			continue
		}
		if _, selected := spec.AgentImages[agent.ID]; selected {
			defs = append(defs, pvcDef{agent.StateVolume.Role, agent.StateVolume.ClaimSuffix, agent.StateVolume.DefaultStorage})
		}
	}
	if spec.WorkerContent {
		defs = append(defs, pvcDef{"worker-content", "-worker-content", "1Gi"})
	}
	return defs
}

func configMapName(containerID string) string { return containerID + "-config" }

// DefaultRefs derives legacy Codex-only references. OMP roles require the saved
// combination and are returned by rendering rather than inferred from an ID.
func DefaultRefs(namespace, containerID string) environment.ObjectRefs {
	pvcs := []string{
		containerID + "-workspace",
		containerID + "-codex",
		containerID + "-paseo",
	}
	return environment.ObjectRefs{
		Namespace: namespace, ContainerID: containerID,
		Deployment: containerID, Service: containerID, ConfigMap: configMapName(containerID),
		PVCs: pvcs, Secret: environment.IPCSecretName(containerID),
		VolumeClaims:   map[string]string{"workspace": containerID + "-workspace", "codex-home": containerID + "-codex", "paseo-home": containerID + "-paseo"},
		IdentitySecret: environment.PaseoIdentitySecretName(containerID),
	}
}

// workerContainerName is the main container name for a resident framework. The
// single common container keeps its historical "codex" name so existing Pods and
// log selection remain valid after the multi-agent switch.
func workerContainerName(framework string) (string, bool) {
	return workerContainerNameWith(residentagents.Default(), framework)
}

func workerContainerNameWith(manifest residentagents.Manifest, framework string) (string, bool) {
	if manifest.Contains(framework) {
		return "codex", true
	}
	return "", false
}

var (
	deployTpl  = template.Must(template.ParseFS(templateFS, "templates/deployment.yaml"))
	serviceTpl = template.Must(template.ParseFS(templateFS, "templates/service.yaml"))
	pvcTpl     = template.Must(template.ParseFS(templateFS, "templates/pvc.yaml"))
	cmTpl      = template.Must(template.ParseFS(templateFS, "templates/configmap.yaml"))
)

// renderWorker 校验并渲染一套 worker 对象。校验在渲染入口完成（fail-closed），
// 不等 k8s API 返回错误。
func renderWorker(spec environment.WorkerSpec) (*renderedBundle, error) {
	return renderWorkerWith(residentagents.Default(), spec)
}

func renderWorkerWith(manifest residentagents.Manifest, spec environment.WorkerSpec) (*renderedBundle, error) {
	if err := validateSpecWith(manifest, &spec); err != nil {
		return nil, err
	}
	dep, err := renderDeploymentWith(manifest, spec)
	if err != nil {
		return nil, err
	}
	svc, err := renderService(spec)
	if err != nil {
		return nil, err
	}
	cm, err := renderConfigMap(spec)
	if err != nil {
		return nil, err
	}
	pvcs, err := renderPVCsWith(manifest, spec)
	if err != nil {
		return nil, err
	}
	if spec.ExistingRefs != nil {
		refs := spec.ExistingRefs
		if err := validateExistingRefsWith(manifest, spec, *refs); err != nil {
			return nil, err
		}
		dep.Name, svc.Name, cm.Name = refs.Deployment, refs.Service, refs.ConfigMap
		dep.Spec.Selector.MatchLabels[LabelWorker] = refs.Deployment
		svc.Spec.Selector[LabelWorker] = refs.Deployment
		for i, def := range selectedPVCsWith(manifest, spec) {
			pvcs[i].Name = refs.VolumeClaims[def.role]
		}
		for i := range dep.Spec.Template.Spec.Volumes {
			v := &dep.Spec.Template.Spec.Volumes[i]
			if v.PersistentVolumeClaim != nil {
				v.PersistentVolumeClaim.ClaimName = refs.VolumeClaims[v.Name]
			}
			if v.ConfigMap != nil {
				v.ConfigMap.Name = refs.ConfigMap
			}
		}
	}
	return &renderedBundle{Deployment: dep, Service: svc, ConfigMap: cm, PVCs: pvcs}, nil
}

func validateSpec(spec *environment.WorkerSpec) error {
	return validateSpecWith(residentagents.Default(), spec)
}

func validateSpecWith(manifest residentagents.Manifest, spec *environment.WorkerSpec) error {
	if !manifest.IsDefault() {
		if err := validateManifestForKubernetes(manifest); err != nil {
			return err
		}
	}
	if spec.ContainerID == "" || len(spec.ContainerID) > maxIDLen || !dns1035LabelRe.MatchString(spec.ContainerID) {
		return fmt.Errorf("%w: container id %q 不合法（需 DNS-1035 label、≤63 字符，全对象命名按最严约束）",
			environment.ErrInvalidSpec, spec.ContainerID)
	}
	if spec.Name == "" || len(spec.Name) > maxNameLn {
		return fmt.Errorf("%w: name 为空或超长（≤%d）", environment.ErrInvalidSpec, maxNameLn)
	}
	if spec.Namespace == "" || !dns1123LabelRe.MatchString(spec.Namespace) {
		return fmt.Errorf("%w: namespace %q 不合法（需 DNS-1123 label）", environment.ErrInvalidSpec, spec.Namespace)
	}
	if _, ok := workerContainerNameWith(manifest, spec.Framework); !ok {
		return fmt.Errorf("%w: framework %q（不支持的常驻框架）", ErrUnsupportedFramework, spec.Framework)
	}
	// This renderer supplies only the legacy terminal topology. Reject a newer
	// accepted capability before reconcile can replace its Pod with this one.
	if spec.WorkerTerminalVersion != "" && spec.WorkerTerminalVersion != "1" {
		return fmt.Errorf("%w: unsupported Worker terminal version %q", environment.ErrInvalidSpec, spec.WorkerTerminalVersion)
	}
	if spec.OMPCustomImageVolumeVersion != "" && spec.OMPCustomImageVolumeVersion != "1" {
		return fmt.Errorf("%w: unsupported OMP custom image volume version %q", environment.ErrInvalidSpec, spec.OMPCustomImageVolumeVersion)
	}
	layoutVersion, err := effectiveStorageLayout(*spec)
	if err != nil {
		return err
	}
	if layoutVersion == environment.StorageLayoutV2 && spec.Bridge == nil {
		return fmt.Errorf("%w: storage layout v2 requires Central bridge configuration", environment.ErrInvalidSpec)
	}
	if err := environment.ValidateWorkerImagesWith(manifest, *spec); err != nil {
		return err
	}
	if _, omp := spec.AgentImages["omp"]; spec.CustomEnabled && !omp {
		return fmt.Errorf("custom runtime requires the OMP agent: %w", environment.ErrInvalidSpec)
	}
	for _, q := range []struct{ what, val string }{
		{"requests.cpu", spec.Resources.Requests.CPU},
		{"requests.memory", spec.Resources.Requests.Memory},
		{"limits.cpu", spec.Resources.Limits.CPU},
		{"limits.memory", spec.Resources.Limits.Memory},
	} {
		if _, err := resource.ParseQuantity(q.val); err != nil {
			return fmt.Errorf("%w: %s %q 不是合法 quantity: %v", environment.ErrInvalidSpec, q.what, q.val, err)
		}
	}
	seen := map[string]bool{}
	for _, ref := range spec.SecretRefs {
		if ref.EnvVar == "PASEO_HOME" {
			return fmt.Errorf("%w: PASEO_HOME is bound to the identity mount", environment.ErrInvalidSpec)
		}
		switch ref.EnvVar {
		case "PASEO_WORKER_URL", "PASEO_WORKER_HOST", "PASEO_WORKER_TLS_SERVER_NAME":
			return fmt.Errorf("%w: %s is derived by the control plane", environment.ErrInvalidSpec, ref.EnvVar)
		}
		if !envVarNameRe.MatchString(ref.EnvVar) {
			return fmt.Errorf("%w: secret ref env var %q 不合法", environment.ErrInvalidSpec, ref.EnvVar)
		}
		if seen[ref.EnvVar] {
			return fmt.Errorf("%w: secret ref env var %q 重复", environment.ErrInvalidSpec, ref.EnvVar)
		}
		seen[ref.EnvVar] = true
		// Secret name / key 在渲染入口按 k8s 规则校验（review #82 F5，
		// fail-closed：不等 apiserver 拒绝）。
		if len(ref.SecretName) > 253 || !dns1123SubdomainRe.MatchString(ref.SecretName) {
			return fmt.Errorf("%w: secret ref %q 的 secret name %q 不合法（DNS-1123 subdomain）",
				environment.ErrInvalidSpec, ref.EnvVar, ref.SecretName)
		}
		if len(ref.Key) > 253 || !secretKeyRe.MatchString(ref.Key) {
			return fmt.Errorf("%w: secret ref %q 的 key %q 不合法（[-._a-zA-Z0-9]）",
				environment.ErrInvalidSpec, ref.EnvVar, ref.Key)
		}
	}
	return nil
}

// platformLabels 平台统一标签（renderer 注入与 Adopt 归属校验的单一来源）。
// worker 标签值 = deployment 名（默认 container ID），与日志读取（worker=<deployment>）
// 及 Service selector 保持一致。
func platformLabels(spec environment.WorkerSpec) map[string]string {
	worker := spec.ContainerID
	if spec.ExistingRefs != nil {
		worker = spec.ExistingRefs.Deployment
	}
	return map[string]string{
		LabelManagedBy:   ManagedByValue,
		LabelContainerID: spec.ContainerID,
		LabelFramework:   spec.Framework,
		LabelWorker:      worker,
	}
}

type deploymentProgramAgent struct {
	Image             string
	VolumeName        string
	MountPath         string
	ImageSubPath      string
	InitContainerName string
	IsImageVolume     bool
}

type deploymentStateVolume struct {
	Role      string
	MountPath string
	ClaimName string
}

type deploymentParams struct {
	PaseoHome             string
	PaseoIdentitySecret   string
	PaseoIdentityPath     string
	PaseoIdentityFilename string
	ID                    string
	Image                 string
	InitCopyAgents        []deploymentProgramAgent
	ProgramAgents         []deploymentProgramAgent
	StateVolumes          []deploymentStateVolume
	OMPSelected           bool
	WorkerContent         bool
	PaseoHomeEmptyDir     bool
	MCP                   bool
	OMPModelsSecret       string
	CPURequest            string
	MemoryRequest         string
	CPULimit              string
	MemoryLimit           string
	SecretRefs            []environment.SecretRef
}

func imageReference(image environment.ImageSpec) string {
	if image.Repository == "" {
		return ""
	}
	return image.Repository + ":" + image.Tag
}

func renderDeployment(spec environment.WorkerSpec) (appsv1.Deployment, error) {
	return renderDeploymentWith(residentagents.Default(), spec)
}

func renderDeploymentWith(manifest residentagents.Manifest, spec environment.WorkerSpec) (appsv1.Deployment, error) {
	layoutVersion, err := effectiveStorageLayout(spec)
	if err != nil {
		return appsv1.Deployment{}, err
	}
	var initCopyAgents []deploymentProgramAgent
	var programAgents []deploymentProgramAgent
	var extraStateVolumes []deploymentStateVolume
	var ompStateVolume, codexStateVolume *deploymentStateVolume
	for _, agent := range manifest.Agents() {
		image, selected := spec.AgentImages[agent.ID]
		if !selected {
			continue
		}
		ref := imageReference(image)
		prog := deploymentProgramAgent{
			Image:             ref,
			VolumeName:        agent.Delivery.VolumeName,
			MountPath:         agent.Delivery.MountPath,
			ImageSubPath:      agent.Delivery.ImageSubPath,
			InitContainerName: agent.Delivery.InitContainerName,
			IsImageVolume:     agent.Delivery.Mode == residentagents.DeliveryImageVolume,
		}
		programAgents = append(programAgents, prog)
		if !prog.IsImageVolume {
			initCopyAgents = append(initCopyAgents, prog)
		}
		if sv := agent.StateVolume; sv != nil {
			entry := deploymentStateVolume{
				Role:      sv.Role,
				MountPath: sv.MountPath,
				ClaimName: spec.ContainerID + sv.ClaimSuffix,
			}
			switch agent.ID {
			case omp.Framework:
				ompStateVolume = &entry
			case "codex":
				codexStateVolume = &entry
			default:
				extraStateVolumes = append(extraStateVolumes, entry)
			}
		}
	}
	// Preserve existing Deployment volume/mount order (omp-state immediately
	// after omp-config, then codex-home, then additional manifest agents).
	stateVolumes := make([]deploymentStateVolume, 0, len(extraStateVolumes)+2)
	if ompStateVolume != nil {
		stateVolumes = append(stateVolumes, *ompStateVolume)
	}
	if codexStateVolume != nil {
		stateVolumes = append(stateVolumes, *codexStateVolume)
	}
	stateVolumes = append(stateVolumes, extraStateVolumes...)

	_, ompSelected := spec.AgentImages[omp.Framework]
	params := deploymentParams{
		PaseoHome:             paseo.IdentityHome,
		PaseoIdentitySecret:   environment.PaseoIdentitySecretName(spec.ContainerID),
		PaseoIdentityPath:     paseo.IdentityPath,
		PaseoIdentityFilename: paseo.IdentityFilename,
		ID:                    spec.ContainerID,
		Image:                 environment.ResidentImage(spec.Image).Reference(),
		InitCopyAgents:        initCopyAgents,
		ProgramAgents:         programAgents,
		StateVolumes:          stateVolumes,
		OMPSelected:           ompSelected,
		CPURequest:            spec.Resources.Requests.CPU,
		MemoryRequest:         spec.Resources.Requests.Memory,
		CPULimit:              spec.Resources.Limits.CPU,
		MemoryLimit:           spec.Resources.Limits.Memory,
		SecretRefs:            spec.SecretRefs,
		WorkerContent:         spec.WorkerContent,
		PaseoHomeEmptyDir:     layoutVersion == environment.StorageLayoutV2,
		MCP:                   spec.MCPVersion == "1",
	}
	if params.OMPSelected {
		params.OMPModelsSecret = OMPModelsSecretName(spec.ContainerID)
	}
	var buf bytes.Buffer
	if err := deployTpl.Execute(&buf, params); err != nil {
		return appsv1.Deployment{}, fmt.Errorf("k8s: 执行 deployment 模板: %w", err)
	}
	var dep appsv1.Deployment
	if err := yaml.Unmarshal(buf.Bytes(), &dep); err != nil {
		return appsv1.Deployment{}, fmt.Errorf("k8s: 解码 deployment 渲染结果: %w", err)
	}
	if err := environment.ValidateGitHubProjection(spec.GHVersion, spec.GitHubSecret); err != nil {
		return dep, err
	}
	if spec.GHVersion != "" {
		dep.Spec.Template.Annotations = map[string]string{"agentplatform.io/gh-version": spec.GHVersion}
		volume := corev1.Volume{Name: "github-auth", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}
		if spec.GitHubSecret != "" {
			if !dns1123SubdomainRe.MatchString(spec.GitHubSecret) {
				return dep, fmt.Errorf("%w: invalid GitHub Secret reference", environment.ErrInvalidSpec)
			}
			mode := int32(0400)
			volume.VolumeSource = corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: spec.GitHubSecret, DefaultMode: &mode,
				Items: []corev1.KeyToPath{{Key: "token", Path: "token"}},
			}}
		}
		dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, volume)
		dep.Spec.Template.Spec.Containers[0].VolumeMounts = append(dep.Spec.Template.Spec.Containers[0].VolumeMounts,
			corev1.VolumeMount{Name: "github-auth", MountPath: "/var/run/agent-platform/github", ReadOnly: true})
	}
	if spec.MCPVersion == "1" {
		if dep.Spec.Template.Annotations == nil {
			dep.Spec.Template.Annotations = map[string]string{}
		}
		dep.Spec.Template.Annotations["agentplatform.io/mcp-version"] = "1"
	}
	if spec.PluginInstallVersion != "" {
		if dep.Spec.Template.Annotations == nil {
			dep.Spec.Template.Annotations = map[string]string{}
		}
		dep.Spec.Template.Annotations["agentplatform.io/plugin-install-version"] = spec.PluginInstallVersion
	}
	if spec.WorkerSkillsVersion == "1" {
		if dep.Spec.Template.Annotations == nil {
			dep.Spec.Template.Annotations = map[string]string{}
		}
		dep.Spec.Template.Annotations["agentplatform.io/worker-skills-version"] = "1"
	}
	if spec.OMPCustomImageVolumeVersion == "1" {
		if dep.Spec.Template.Annotations == nil {
			dep.Spec.Template.Annotations = map[string]string{}
		}
		dep.Spec.Template.Annotations["agentplatform.io/omp-custom-image-volume-version"] = "1"
	}
	if err := projectLark(&dep, spec); err != nil {
		return dep, err
	}
	dep.Labels = platformLabels(spec)
	// Replicas 期望覆盖（#117）：nil 保持模板的 1；released 置 &0 进对拍收敛。
	if spec.Replicas != nil {
		replicas := *spec.Replicas
		dep.Spec.Replicas = &replicas
	}
	// Pod template = 统一标签 + app legacy（保留以避免 worker 滚动，见 k8s.go）。
	podLabels := make(map[string]string, len(dep.Labels)+1)
	for k, v := range dep.Labels {
		podLabels[k] = v
	}
	podLabels[LabelAppLegacy] = AppLegacyCodex
	dep.Spec.Template.Labels = podLabels
	if dep.Annotations == nil {
		dep.Annotations = map[string]string{}
	}
	dep.Annotations[AnnotationDisplayName] = spec.Name
	if layoutVersion == environment.StorageLayoutV2 {
		dep.Annotations[AnnotationStorageLayoutVersion] = environment.StorageLayoutV2
	}
	setWorkerPodUID(&dep.Spec.Template.Spec.Containers[0])
	if spec.CustomEnabled {
		if spec.OMPCustomImageVolumeVersion == "1" {
			addOMPCustomImageMount(&dep.Spec.Template.Spec)
		} else {
			useOMPAssetCopy(&dep.Spec.Template.Spec, true)
		}
	}
	if spec.Bridge != nil {
		if err := renderBridgePod(&dep, spec); err != nil {
			return dep, err
		}
	}
	if spec.Bridge != nil && spec.WorkerTerminalVersion == "1" {
		podLabels["agentplatform.io/worker-terminal"] = "v1"
		worker := &dep.Spec.Template.Spec.Containers[0]
		worker.Env = append(worker.Env, corev1.EnvVar{Name: "WORKER_TERMINAL_LISTEN", Value: "$(AP_BRIDGE_POD_IP):4602"})
		worker.Ports = append(worker.Ports, corev1.ContainerPort{Name: "terminal", ContainerPort: terminalPort})
	}
	return dep, nil
}

const workerPodUIDEnv = "POD_UID"

func setWorkerPodUID(container *corev1.Container) {
	env := corev1.EnvVar{
		Name: workerPodUIDEnv,
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.uid"},
		},
	}
	for i := range container.Env {
		if container.Env[i].Name == env.Name {
			container.Env[i] = env
			return
		}
	}
	container.Env = append(container.Env, env)
}

func renderService(spec environment.WorkerSpec) (corev1.Service, error) {
	var buf bytes.Buffer
	if err := serviceTpl.Execute(&buf, map[string]string{"ID": spec.ContainerID}); err != nil {
		return corev1.Service{}, fmt.Errorf("k8s: 执行 service 模板: %w", err)
	}
	var svc corev1.Service
	if err := yaml.Unmarshal(buf.Bytes(), &svc); err != nil {
		return corev1.Service{}, fmt.Errorf("k8s: 解码 service 渲染结果: %w", err)
	}
	svc.Labels = platformLabels(spec)
	if spec.Bridge != nil {
		svc.Spec.Ports[0] = corev1.ServicePort{Name: "bridge", Port: bridgePort, TargetPort: intstr.FromInt32(bridgePort)}
	}
	if spec.Bridge != nil && spec.WorkerTerminalVersion == "1" {
		svc.Spec.Ports = append(svc.Spec.Ports,
			corev1.ServicePort{Name: "terminal", Port: terminalPort, TargetPort: intstr.FromInt32(terminalPort)})
	}
	return svc, nil
}

func renderConfigMap(spec environment.WorkerSpec) (corev1.ConfigMap, error) {
	var buf bytes.Buffer
	if err := cmTpl.Execute(&buf, map[string]string{"ID": spec.ContainerID}); err != nil {
		return corev1.ConfigMap{}, fmt.Errorf("k8s: 执行 configmap 模板: %w", err)
	}
	var cm corev1.ConfigMap
	if err := yaml.Unmarshal(buf.Bytes(), &cm); err != nil {
		return corev1.ConfigMap{}, fmt.Errorf("k8s: 解码 configmap 渲染结果: %w", err)
	}
	cm.Labels = platformLabels(spec)
	// Keep the shared ConfigMap name; native inputs follow the selected agents.
	cm.Data = map[string]string{
		CMKeyPaseoConfigJSON:   spec.Config.PaseoConfigJSON,
		CMKeyDesiredConfigJSON: spec.Config.DesiredConfigJSON,
	}
	if spec.MCPVersion == "1" {
		cm.Data["mcp-digest"] = spec.Config.MCPDigest
	}
	if _, selected := spec.AgentImages["codex"]; selected {
		cm.Data[CMKeyConfigTOML] = spec.Config.ConfigTOML
		cm.Data[CMKeyModelCatalogJSON] = spec.Config.ModelCatalogJSON
	}
	if spec.OMP != nil {
		cm.Data[CMKeyOMPConfigYML] = spec.OMP.ConfigYAML
	}
	return cm, nil
}

func renderPVCsWith(manifest residentagents.Manifest, spec environment.WorkerSpec) ([]corev1.PersistentVolumeClaim, error) {
	defs := selectedPVCsWith(manifest, spec)
	pvcs := make([]corev1.PersistentVolumeClaim, 0, len(defs))
	for _, d := range defs {
		var buf bytes.Buffer
		if err := pvcTpl.Execute(&buf, struct{ Name, Storage string }{spec.ContainerID + d.suffix, d.storage}); err != nil {
			return nil, fmt.Errorf("k8s: 执行 pvc 模板: %w", err)
		}
		var pvc corev1.PersistentVolumeClaim
		if err := yaml.Unmarshal(buf.Bytes(), &pvc); err != nil {
			return nil, fmt.Errorf("k8s: 解码 pvc 渲染结果: %w", err)
		}
		pvc.Labels = platformLabels(spec)
		pvcs = append(pvcs, pvc)
	}
	return pvcs, nil
}

func volumeClaims(volumes []corev1.Volume) map[string]string {
	claims := make(map[string]string)
	for _, volume := range volumes {
		if volume.PersistentVolumeClaim != nil {
			claims[volume.Name] = volume.PersistentVolumeClaim.ClaimName
		}
	}
	return claims
}
