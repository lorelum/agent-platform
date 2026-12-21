package k8s

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/paseo"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func testManifestWithThirdImageVolumeAgent(t *testing.T, allowAdopt bool) residentagents.Manifest {
	t.Helper()
	entries := append(residentagents.Default().Agents(), residentagents.Agent{
		ID:          "agy",
		DisplayName: "AGY",
		ImageName:   "agy-assets",
		Delivery: residentagents.Delivery{
			Mode:         residentagents.DeliveryImageVolume,
			VolumeName:   "agy-program",
			MountPath:    "/opt/agents/agy",
			ImageSubPath: "opt/agent-assets/agy",
		},
		StateVolume: &residentagents.StateVolume{
			Role:           "agy-state",
			ClaimSuffix:    "-agy-state",
			MountPath:      "/var/lib/agy-state",
			DefaultStorage: "2Gi",
		},
		AssemblyCapabilities: residentagents.AssemblyCapabilities{Instructions: true, MCP: true, Plugins: false},
		AllowAdopt:           allowAdopt,
	})
	m, err := residentagents.New(entries)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestValidateManifestForKubernetesRejectsInvalidResources(t *testing.T) {
	if err := validateManifestForKubernetes(residentagents.Default()); err != nil {
		t.Fatalf("default manifest rejected: %v", err)
	}
	cases := []struct {
		name  string
		agent residentagents.Agent
	}{
		{
			name: "invalid-default-storage",
			agent: residentagents.Agent{
				ID:          "agy",
				DisplayName: "AGY",
				ImageName:   "agy-assets",
				Delivery: residentagents.Delivery{
					Mode:         residentagents.DeliveryImageVolume,
					VolumeName:   "agy-program",
					MountPath:    "/opt/agents/agy",
					ImageSubPath: "opt/agent-assets/agy",
				},
				StateVolume: &residentagents.StateVolume{
					Role:           "agy-state",
					ClaimSuffix:    "-agy-state",
					MountPath:      "/var/lib/agy-state",
					DefaultStorage: "not-a-quantity",
				},
			},
		},
		{
			name: "reserved-bridge-volume",
			agent: residentagents.Agent{
				ID:          "agy",
				DisplayName: "AGY",
				ImageName:   "agy-assets",
				Delivery: residentagents.Delivery{
					Mode:         residentagents.DeliveryImageVolume,
					VolumeName:   bridgeVolume,
					MountPath:    "/opt/agents/agy",
					ImageSubPath: "opt/agent-assets/agy",
				},
			},
		},
		{
			name: "reserved-omp-config-mount-path",
			agent: residentagents.Agent{
				ID:          "agy",
				DisplayName: "AGY",
				ImageName:   "agy-assets",
				Delivery: residentagents.Delivery{
					Mode:         residentagents.DeliveryImageVolume,
					VolumeName:   "agy-program",
					MountPath:    "/opt/agents/agy",
					ImageSubPath: "opt/agent-assets/agy",
				},
				StateVolume: &residentagents.StateVolume{
					Role:           "agy-state",
					ClaimSuffix:    "-agy-state",
					MountPath:      "/etc/omp-config",
					DefaultStorage: "1Gi",
				},
			},
		},
		{
			name: "reserved-ipc-mount-path",
			agent: residentagents.Agent{
				ID:          "agy",
				DisplayName: "AGY",
				ImageName:   "agy-assets",
				Delivery: residentagents.Delivery{
					Mode:         residentagents.DeliveryImageVolume,
					VolumeName:   "agy-program",
					MountPath:    "/opt/agents/agy",
					ImageSubPath: "opt/agent-assets/agy",
				},
				StateVolume: &residentagents.StateVolume{
					Role:           "agy-state",
					ClaimSuffix:    "-agy-state",
					MountPath:      "/etc/ipc",
					DefaultStorage: "1Gi",
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := residentagents.New([]residentagents.Agent{tc.agent})
			if err != nil {
				t.Fatal(err)
			}
			if err := validateManifestForKubernetes(m); !errors.Is(err, environment.ErrInvalidSpec) {
				t.Fatalf("validateManifestForKubernetes(%s) err = %v, want ErrInvalidSpec", tc.name, err)
			}
		})
	}
}

func TestResidentImagesMatchEnforcesDeliveryMode(t *testing.T) {
	manifest := testManifestWithThirdImageVolumeAgent(t, false)
	base := environment.ResidentImage{Repository: "ghcr.io/lorelum/agent-platform/resident-worker", Tag: "baseline-v1.0"}
	codexImg := environment.ResidentImage{Repository: "ghcr.io/lorelum/agent-platform/codex-assets", Tag: "baseline-v1.0"}
	ompImg := environment.ResidentImage{Repository: "ghcr.io/lorelum/agent-platform/omp-assets", Tag: "baseline-v1.0"}
	agyImg := environment.ResidentImage{Repository: "ghcr.io/lorelum/agent-platform/agy-assets", Tag: "baseline-v1.0"}

	// Mounting the entire image instead of its program directory is not valid.
	codexAsImageVol := corev1.PodSpec{
		Containers: []corev1.Container{{
			Name:  "codex",
			Image: base.Reference(),
			VolumeMounts: []corev1.VolumeMount{{
				Name:      "codex-program",
				MountPath: "/opt/agents/codex",
				ReadOnly:  true,
			}},
		}},
		Volumes: []corev1.Volume{{
			Name:         "codex-program",
			VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: codexImg.Reference()}},
		}},
	}
	target := &environment.ResidentCombination{
		Base:   base,
		Agents: map[string]environment.ResidentImage{"codex": codexImg},
	}
	if residentImagesMatchWith(manifest, codexAsImageVol, target) {
		t.Fatal("accepted Codex image without its program subpath")
	}

	// A whole-volume mount matches the empty subpath of an init-copy declaration.
	// Only the delivery mode distinguishes it from an allowed image source.
	codex, _ := manifest.Lookup("codex")
	codex.Delivery.Mode = residentagents.DeliveryInitCopy
	codex.Delivery.ImageSubPath = ""
	copyOnly, err := residentagents.New([]residentagents.Agent{codex})
	if err != nil {
		t.Fatal(err)
	}
	if residentImagesMatchWith(copyOnly, codexAsImageVol, target) {
		t.Error("matched an image volume for an init-copy-only agent")
	}
	client, cs := seedLiveWorker(t)
	client.manifest = copyOnly
	deps := cs.AppsV1().Deployments("agents")
	dep, err := deps.Get(t.Context(), "ctr-live", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := &dep.Spec.Template.Spec
	pod.Volumes = append(pod.Volumes, codexAsImageVol.Volumes...)
	pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, codexAsImageVol.Containers[0].VolumeMounts...)
	if _, err := deps.Update(t.Context(), dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.InspectWorker(t.Context(), dep.Name); !errors.Is(err, environment.ErrIncomplete) {
		t.Fatalf("image volume for init-copy-only agent: got %v, want ErrIncomplete", err)
	}

	// 2. Third agent (image-volume only, no initContainerName) delivered via initContainer must NOT match.
	agyAsInitCopy := corev1.PodSpec{
		InitContainers: []corev1.Container{{
			Name:  "agy-assets",
			Image: agyImg.Reference(),
		}},
		Containers: []corev1.Container{{
			Name:  "codex",
			Image: base.Reference(),
		}},
	}
	if residentImagesMatchWith(manifest, agyAsInitCopy, &environment.ResidentCombination{
		Base:   base,
		Agents: map[string]environment.ResidentImage{"agy": agyImg},
	}) {
		t.Fatal("residentImagesMatchWith accepted undeclared init-copy fallback for image-volume third agent")
	}

	// 3. OMP legitimate historical init-copy layout (explicitly declared initContainerName) must still match.
	ompLegacyCopy := corev1.PodSpec{
		InitContainers: []corev1.Container{{
			Name:  ompAssetContainer,
			Image: ompImg.Reference(),
		}},
		Containers: []corev1.Container{{
			Name:  "codex",
			Image: base.Reference(),
		}},
	}
	if !residentImagesMatchWith(manifest, ompLegacyCopy, &environment.ResidentCombination{
		Base:   base,
		Agents: map[string]environment.ResidentImage{"omp": ompImg},
	}) {
		t.Fatal("residentImagesMatchWith rejected OMP legitimate historical copy layout")
	}
}

// buildPreRefactorLegacyDeployment constructs the exact pre-#539 (148c53a)
// Deployment layout independently of renderWorker so order regressions cannot
// hide behind self-consistent renderer output.
func buildPreRefactorLegacyDeployment(spec environment.WorkerSpec, ompCopy bool) *appsv1.Deployment {
	one := int32(1)
	hostUsers := false
	automount := false
	unmasked := corev1.UnmaskedProcMount
	mode440 := int32(0440)
	mode400 := int32(0400)
	_, hasCodex := spec.AgentImages["codex"]
	_, hasOMP := spec.AgentImages["omp"]

	resReq := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(spec.Resources.Requests.CPU),
			corev1.ResourceMemory: resource.MustParse(spec.Resources.Requests.Memory),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(spec.Resources.Limits.CPU),
			corev1.ResourceMemory: resource.MustParse(spec.Resources.Limits.Memory),
		},
	}

	var inits []corev1.Container
	if hasCodex {
		inits = append(inits, corev1.Container{
			Name:    "codex-assets",
			Image:   imageReference(spec.AgentImages["codex"]),
			Command: []string{"/usr/local/bin/export-agent-assets"},
			Args:    []string{"/opt/agents/codex"},
			VolumeMounts: []corev1.VolumeMount{{
				Name:      "codex-program",
				MountPath: "/opt/agents/codex",
			}},
			Resources: *resReq.DeepCopy(),
		})
	}

	var mounts []corev1.VolumeMount
	var volumes []corev1.Volume
	if hasCodex {
		mounts = append(mounts, corev1.VolumeMount{Name: "codex-program", MountPath: "/opt/agents/codex", ReadOnly: true})
		volumes = append(volumes, corev1.Volume{Name: "codex-program", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	}
	if hasOMP {
		if ompCopy {
			args := []string{ompProgramPath}
			if spec.CustomEnabled {
				args = append(args, "--custom-enabled")
			}
			inits = append(inits, corev1.Container{
				Name:    ompAssetContainer,
				Image:   imageReference(spec.AgentImages["omp"]),
				Command: []string{"/usr/local/bin/export-agent-assets"},
				Args:    args,
				VolumeMounts: []corev1.VolumeMount{{
					Name:      ompProgramVolume,
					MountPath: ompProgramPath,
				}},
				Resources: *resReq.DeepCopy(),
			})
			mounts = append(mounts, corev1.VolumeMount{Name: ompProgramVolume, MountPath: ompProgramPath, ReadOnly: spec.CustomEnabled})
			volumes = append(volumes, corev1.Volume{Name: ompProgramVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		} else {
			mounts = append(mounts, corev1.VolumeMount{Name: ompProgramVolume, MountPath: ompProgramPath, SubPath: ompImageSubPath, ReadOnly: true})
			volumes = append(volumes, corev1.Volume{Name: ompProgramVolume, VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: imageReference(spec.AgentImages["omp"]), PullPolicy: corev1.PullIfNotPresent}}})
		}
	}
	mounts = append(mounts, corev1.VolumeMount{Name: "workspace", MountPath: "/workspace"})
	volumes = append(volumes, corev1.Volume{Name: "workspace", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: spec.ContainerID + "-workspace"}}})
	if spec.WorkerContent {
		mounts = append(mounts, corev1.VolumeMount{Name: "worker-content", MountPath: "/var/lib/worker-content"})
		volumes = append(volumes, corev1.Volume{Name: "worker-content", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: spec.ContainerID + "-worker-content"}}})
	}
	if hasOMP {
		mounts = append(mounts,
			corev1.VolumeMount{Name: ompConfigVolume, MountPath: "/etc/omp-config", ReadOnly: true},
			corev1.VolumeMount{Name: "omp-state", MountPath: "/var/lib/omp-state"},
		)
		volumes = append(volumes,
			corev1.Volume{
				Name: ompConfigVolume,
				VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
					DefaultMode: &mode440,
					Sources: []corev1.VolumeProjection{
						{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: spec.ContainerID + "-config"}, Items: []corev1.KeyToPath{{Key: "config.yml", Path: "config.yml"}}}},
						{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: OMPModelsSecretName(spec.ContainerID)}, Items: []corev1.KeyToPath{{Key: "models.yml", Path: "models.yml"}}}},
					},
				}},
			},
			corev1.Volume{Name: "omp-state", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: spec.ContainerID + "-omp-state"}}},
		)
	}
	if hasCodex {
		mounts = append(mounts, corev1.VolumeMount{Name: "codex-home", MountPath: "/root/.codex"})
		volumes = append(volumes, corev1.Volume{Name: "codex-home", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: spec.ContainerID + "-codex"}}})
	}
	mounts = append(mounts,
		corev1.VolumeMount{Name: "paseo-home", MountPath: "/root/.paseo"},
		corev1.VolumeMount{Name: paseoIdentityVolume, MountPath: paseo.IdentityPath, SubPath: paseo.IdentityFilename, ReadOnly: true},
		corev1.VolumeMount{Name: "codex-config", MountPath: "/etc/codex-config", ReadOnly: true},
		corev1.VolumeMount{Name: "ipc-token", MountPath: "/etc/ipc", ReadOnly: true},
	)
	if hasOMP && spec.CustomEnabled && !ompCopy {
		mounts = append(mounts, corev1.VolumeMount{
			Name:      ompProgramVolume,
			MountPath: ompCustomRunnerPath,
			SubPath:   ompCustomRunnerSubPath,
			ReadOnly:  true,
		})
	}
	volumes = append(volumes,
		corev1.Volume{Name: "paseo-home", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: spec.ContainerID + "-paseo"}}},
		corev1.Volume{Name: "codex-config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: spec.ContainerID + "-config"}}}},
		corev1.Volume{Name: "ipc-token", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: environment.IPCSecretName(spec.ContainerID)}}},
		corev1.Volume{Name: paseoIdentityVolume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: environment.PaseoIdentitySecretName(spec.ContainerID), DefaultMode: &mode400, Items: []corev1.KeyToPath{{Key: paseo.IdentityFilename, Path: paseo.IdentityFilename}}}}},
	)

	env := []corev1.EnvVar{{Name: "IPC_TOKEN_FILE", Value: "/etc/ipc/token"}}
	for _, ref := range spec.SecretRefs {
		env = append(env, corev1.EnvVar{
			Name: ref.EnvVar,
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: ref.SecretName},
				Key:                  ref.Key,
			}},
		})
	}
	env = append(env,
		corev1.EnvVar{Name: "PASEO_HOME", Value: paseo.IdentityHome},
		corev1.EnvVar{Name: workerPodUIDEnv, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.uid"}}},
	)

	labels := platformLabels(spec)
	podLabels := map[string]string{LabelAppLegacy: AppLegacyCodex}
	for k, v := range labels {
		podLabels[k] = v
	}
	var podAnnotations map[string]string
	if spec.OMPCustomImageVolumeVersion == "1" && !ompCopy {
		podAnnotations = map[string]string{"agentplatform.io/omp-custom-image-volume-version": "1"}
	}

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        spec.ContainerID,
			Namespace:   spec.Namespace,
			Labels:      labels,
			Annotations: map[string]string{AnnotationDisplayName: spec.Name},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{LabelWorker: spec.ContainerID}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels, Annotations: podAnnotations},
				Spec: corev1.PodSpec{
					HostUsers:                    &hostUsers,
					AutomountServiceAccountToken: &automount,
					InitContainers:               inits,
					Containers: []corev1.Container{{
						Name:            "codex",
						Image:           environment.ResidentImage(spec.Image).Reference(),
						ImagePullPolicy: corev1.PullIfNotPresent,
						SecurityContext: &corev1.SecurityContext{
							SeccompProfile:  &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
							AppArmorProfile: &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined},
							ProcMount:       &unmasked,
						},
						Command: []string{"/usr/local/bin/resident-start"},
						Env:     env,
						Ports: []corev1.ContainerPort{
							{ContainerPort: 6767},
							{ContainerPort: 4600},
						},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler:        corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/api/health", Port: intstr.FromInt32(6767)}},
							InitialDelaySeconds: 15,
							PeriodSeconds:       15,
						},
						LivenessProbe: &corev1.Probe{
							ProbeHandler:        corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(4600)}},
							InitialDelaySeconds: 30,
							PeriodSeconds:       30,
						},
						VolumeMounts: mounts,
						Resources:    resReq,
					}},
					Volumes: volumes,
				},
			},
		},
	}
}

func TestLegacyDeploymentBaselinesReconcileWithoutDrift(t *testing.T) {
	cases := []struct {
		name      string
		codex     bool
		omp       bool
		ompCopy   bool
		custom    bool
		customImg bool
	}{
		{"codex-only", true, false, false, false, false},
		{"omp-only-image", false, true, false, false, false},
		{"omp-only-copy", false, true, true, false, false},
		{"dual", true, true, false, false, false},
		{"dual-copy", true, true, true, false, false},
		{"dual-custom-copy", true, true, true, true, false},
		{"custom-copy", false, true, true, true, false},
		{"custom-image", false, true, false, true, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, cs := newFakeOperator(t)
			spec := bothAgentSpec()
			spec.WorkerContent = false
			if !tc.codex {
				delete(spec.AgentImages, "codex")
				spec.Framework = "omp"
			}
			if !tc.omp {
				delete(spec.AgentImages, "omp")
				spec.OMP = nil
			}
			spec.CustomEnabled = tc.custom
			if tc.customImg {
				spec.OMPCustomImageVolumeVersion = "1"
			}
			if tc.omp {
				models := []byte("providers: {}\n")
				spec.OMP.ModelsSHA256 = fmt.Sprintf("%x", sha256.Sum256(models))
				modelsStore, err := NewOMPSecrets(c)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := modelsStore.EnsureInstanceModels(ctx, spec.ContainerID, models); err != nil {
					t.Fatal(err)
				}
			}

			// Seed pre-refactor Deployment, Service, ConfigMap, PVCs, and Secrets independently.
			legacyDep := buildPreRefactorLegacyDeployment(spec, tc.ompCopy)
			if err := c.provisionPaseoPassword(ctx, spec, &renderedBundle{Deployment: *legacyDep}); err != nil {
				t.Fatal(err)
			}
			if err := c.provisionPaseoIdentity(ctx, spec, &renderedBundle{Deployment: *legacyDep}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.GetOrCreateIPCToken(ctx, spec.ContainerID); err != nil {
				t.Fatal(err)
			}
			if _, err := cs.AppsV1().Deployments(spec.Namespace).Create(ctx, legacyDep, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			svc, err := renderService(spec)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cs.CoreV1().Services(spec.Namespace).Create(ctx, &svc, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			cm, err := renderConfigMap(spec)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cs.CoreV1().ConfigMaps(spec.Namespace).Create(ctx, &cm, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			claims := map[string]string{
				"workspace":  spec.ContainerID + "-workspace",
				"paseo-home": spec.ContainerID + "-paseo",
			}
			if tc.codex {
				claims["codex-home"] = spec.ContainerID + "-codex"
			}
			if tc.omp {
				claims["omp-state"] = spec.ContainerID + "-omp-state"
			}
			for _, name := range claims {
				if _, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Create(ctx, &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: spec.Namespace, Labels: platformLabels(spec)},
				}, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}

			refs := environment.ObjectRefs{
				Namespace:      spec.Namespace,
				ContainerID:    spec.ContainerID,
				Deployment:     spec.ContainerID,
				Service:        spec.ContainerID,
				ConfigMap:      spec.ContainerID + "-config",
				VolumeClaims:   claims,
				IdentitySecret: environment.PaseoIdentitySecretName(spec.ContainerID),
				Secret:         environment.IPCSecretName(spec.ContainerID),
			}
			spec.ExistingRefs = &refs
			cs.ClearActions()

			res, err := c.Reconcile(ctx, spec)
			if err != nil {
				t.Fatalf("Reconcile(%s) error: %v", tc.name, err)
			}
			if res.Changed {
				t.Fatalf("Reconcile(%s) reported drift against pre-refactor baseline: %+v", tc.name, res)
			}
			for _, action := range cs.Actions() {
				if action.GetResource().Resource == "deployments" && action.GetVerb() == "update" {
					t.Fatalf("Reconcile(%s) unexpectedly updated pre-refactor Deployment", tc.name)
				}
			}
		})
	}
}

func TestDualImageVolumeAgentReconcileObserveAndReverseClaims(t *testing.T) {
	ctx := t.Context()
	manifest := testManifestWithThirdImageVolumeAgent(t, false)
	c, cs := newFakeOperator(t)
	c.manifest = manifest

	models := []byte("providers: {}\n")
	modelsStore, err := NewOMPSecrets(c)
	if err != nil {
		t.Fatal(err)
	}
	spec := bridgeProjectionTestSpec()
	spec.Bridge = nil
	spec.CustomEnabled = true
	spec.OMPCustomImageVolumeVersion = "1"
	delete(spec.AgentImages, "codex")
	spec.Framework = "omp"
	spec.OMP.ModelsSHA256 = fmt.Sprintf("%x", sha256.Sum256(models))
	wantOMPImage := imageReference(spec.AgentImages["omp"])
	spec.AgentImages["agy"] = environment.ImageSpec{
		Repository: "ghcr.io/lorelum/agent-platform/agy-assets",
		Tag:        "baseline-v1.0",
	}
	if _, err := modelsStore.EnsureInstanceModels(ctx, spec.ContainerID, models); err != nil {
		t.Fatal(err)
	}

	refs, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	spec.ExistingRefs = &refs

	// Verify reverse role extraction matches CreationRefsWith for the third agent.
	dep, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	reverseRoles, err := residentVolumeClaimsWith(manifest, dep.Spec.Template.Spec)
	if err != nil {
		t.Fatalf("residentVolumeClaimsWith: %v", err)
	}
	createdRefs, err := environment.CreationRefsWith(manifest, spec.ContainerID, environment.ResidentCombination{
		Base: environment.ResidentImage(spec.Image),
		Agents: map[string]environment.ResidentImage{
			"omp": environment.ResidentImage(spec.AgentImages["omp"]),
			"agy": environment.ResidentImage(spec.AgentImages["agy"]),
		},
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if reverseRoles["agy-state"] != createdRefs.VolumeClaims["agy-state"] || reverseRoles["omp-state"] != createdRefs.VolumeClaims["omp-state"] {
		t.Fatalf("reverse roles %+v do not match creation claims %+v", reverseRoles, createdRefs.VolumeClaims)
	}

	// Preserve an unmanaged scratch volume/mount and an unmanaged image volume/mount across image updates.
	dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes,
		corev1.Volume{
			Name:         "custom-scratch",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
		corev1.Volume{
			Name:         "extra-tool-image",
			VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: "ghcr.io/example/extra-tool:v1"}},
		},
	)
	dep.Spec.Template.Spec.Containers[0].VolumeMounts = append(dep.Spec.Template.Spec.Containers[0].VolumeMounts,
		corev1.VolumeMount{
			Name:      "custom-scratch",
			MountPath: "/tmp/custom-scratch",
		},
		corev1.VolumeMount{
			Name:      "extra-tool-image",
			MountPath: "/opt/extra-tool",
			ReadOnly:  true,
		},
	)
	if _, err := cs.AppsV1().Deployments(spec.Namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Update ONLY the third agent image and run a real Reconcile.
	spec.AgentImages["agy"] = environment.ImageSpec{
		Repository: "ghcr.io/lorelum/agent-platform/agy-assets",
		Tag:        "baseline-v2.0",
	}
	res, err := c.Reconcile(ctx, spec)
	if err != nil || !res.Changed {
		t.Fatalf("Reconcile third agent image update: res=%+v err=%v", res, err)
	}

	updatedDep, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	agyVol := volumeByName(updatedDep.Spec.Template.Spec.Volumes, "agy-program")
	ompVol := volumeByName(updatedDep.Spec.Template.Spec.Volumes, "omp-program")
	if agyVol == nil || agyVol.Image == nil || agyVol.Image.Reference != "ghcr.io/lorelum/agent-platform/agy-assets:baseline-v2.0" {
		t.Fatalf("agy-program image volume not updated: %+v", agyVol)
	}
	if ompVol == nil || ompVol.Image == nil || ompVol.Image.Reference != wantOMPImage {
		t.Fatalf("omp-program unexpectedly changed: got %+v, want %q", ompVol, wantOMPImage)
	}
	// Verify both OMP Custom dual subPath mounts survived intact.
	updatedMounts := updatedDep.Spec.Template.Spec.Containers[0].VolumeMounts
	hasMount := func(name, mountPath, subPath string) bool {
		return slices.ContainsFunc(updatedMounts, func(m corev1.VolumeMount) bool {
			return m.Name == name && m.MountPath == mountPath && m.SubPath == subPath && m.ReadOnly
		})
	}
	if !hasMount(ompProgramVolume, ompProgramPath, ompImageSubPath) {
		t.Fatalf("OMP main program mount missing after third-agent update: %+v", updatedMounts)
	}
	if !hasMount(ompProgramVolume, ompCustomRunnerPath, ompCustomRunnerSubPath) {
		t.Fatalf("OMP Custom runner mount missing after third-agent update: %+v", updatedMounts)
	}
	if volumeByName(updatedDep.Spec.Template.Spec.Volumes, "custom-scratch") == nil {
		t.Fatal("unmanaged scratch volume was dropped on reconcile")
	}
	if extra := volumeByName(updatedDep.Spec.Template.Spec.Volumes, "extra-tool-image"); extra == nil || extra.Image == nil {
		t.Fatalf("unmanaged image volume was dropped while leaving a dangling mount: %+v", extra)
	}

	// Second Reconcile must converge with zero changes.
	res2, err := c.Reconcile(ctx, spec)
	if err != nil || res2.Changed {
		t.Fatalf("second Reconcile unexpectedly drifted: res=%+v err=%v", res2, err)
	}

	// ObserveResident must match both image volumes and report both images.
	updatedDep.Generation = 2
	updatedDep.Status.ObservedGeneration = 2
	updatedDep.UID = types.UID("dep-uid-1")
	if _, err := cs.AppsV1().Deployments(spec.Namespace).Update(ctx, updatedDep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      refs.Deployment + "-rs",
			Namespace: spec.Namespace,
			UID:       types.UID("rs-uid-1"),
			Labels:    updatedDep.Labels,
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       "Deployment",
				UID:        updatedDep.UID,
				Controller: boolPtr(true),
			}},
		},
		Spec: appsv1.ReplicaSetSpec{Template: updatedDep.Spec.Template},
	}
	if _, err := cs.AppsV1().ReplicaSets(spec.Namespace).Create(ctx, rs, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      refs.Deployment + "-pod",
			Namespace: spec.Namespace,
			UID:       types.UID("pod-uid-1"),
			Labels:    updatedDep.Labels,
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       "ReplicaSet",
				UID:        rs.UID,
				Controller: boolPtr(true),
			}},
		},
		Spec: updatedDep.Spec.Template.Spec,
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:    "codex",
				Ready:   true,
				ImageID: "sha256:base",
				State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
	if _, err := cs.CoreV1().Pods(spec.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	target := &environment.ResidentCombination{
		Base: environment.ResidentImage(spec.Image),
		Agents: map[string]environment.ResidentImage{
			"omp": environment.ResidentImage(spec.AgentImages["omp"]),
			"agy": environment.ResidentImage(spec.AgentImages["agy"]),
		},
	}
	obs, err := c.ObserveResident(ctx, spec.ContainerID, refs, target, nil)
	if err != nil {
		t.Fatalf("ObserveResident: %v", err)
	}
	if !obs.TemplateMatches || len(obs.Pods) != 1 || !obs.Pods[0].Target {
		t.Fatalf("ObserveResident did not match dual image-volume target: %+v", obs)
	}
	if obs.Pods[0].Images["agy-assets"] != "ghcr.io/lorelum/agent-platform/agy-assets:baseline-v2.0" ||
		obs.Pods[0].Images["omp-assets"] != wantOMPImage {
		t.Fatalf("observed images missing dual image-volume entries: %+v", obs.Pods[0].Images)
	}

	// Tamper live mounted PVC identity -> Resume must reject with ErrSpecDrift.
	tampered := updatedDep.DeepCopy()
	volumeByName(tampered.Spec.Template.Spec.Volumes, "agy-state").PersistentVolumeClaim.ClaimName = "wrong-agy-pvc"
	if _, err := cs.AppsV1().Deployments(spec.Namespace).Update(ctx, tampered, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resume(ctx, spec, refs); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("Resume with tampered third agent PVC err = %v, want ErrSpecDrift", err)
	}

	// Restore valid Deployment mount, then delete required third agent PVC -> ErrObjectNotFound (no empty PVC recreated).
	if _, err := cs.AppsV1().Deployments(spec.Namespace).Update(ctx, updatedDep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Delete(ctx, refs.VolumeClaims["agy-state"], metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resume(ctx, spec, refs); !errors.Is(err, environment.ErrObjectNotFound) {
		t.Fatalf("Resume with deleted third agent PVC err = %v, want ErrObjectNotFound", err)
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Get(ctx, refs.VolumeClaims["agy-state"], metav1.GetOptions{}); err == nil {
		t.Fatal("Resume recreated deleted third agent PVC")
	}
}

func TestInspectWorkerRejectsUnadoptableThirdAgentWithoutOtherBlockers(t *testing.T) {
	ctx := t.Context()
	manifest := testManifestWithThirdImageVolumeAgent(t, false)

	addSplitCodexAssets := func(dep *appsv1.Deployment) {
		dep.Spec.Template.Spec.InitContainers = append(dep.Spec.Template.Spec.InitContainers, corev1.Container{
			Name:         "codex-assets",
			Image:        "ghcr.io/lorelum/agent-platform/codex-assets:baseline-v2.15",
			VolumeMounts: []corev1.VolumeMount{{Name: "codex-program", MountPath: "/opt/agents/codex"}},
		})
		dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{
			Name:         "codex-program",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		})
		dep.Spec.Template.Spec.Containers[0].VolumeMounts = append(dep.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      "codex-program",
			MountPath: "/opt/agents/codex",
			ReadOnly:  true,
		})
	}

	// Positive control: real split Codex-only Deployment passes InspectWorker and derives AgentImages["codex"].
	splitClient, splitCS := seedLiveWorker(t)
	splitClient.manifest = manifest
	splitDep, err := splitCS.AppsV1().Deployments("agents").Get(ctx, "ctr-live", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	addSplitCodexAssets(splitDep)
	if _, err := splitCS.AppsV1().Deployments("agents").Update(ctx, splitDep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	splitSpec, err := splitClient.InspectWorker(ctx, "ctr-live")
	if err != nil {
		t.Fatalf("adoptable split Codex-only fixture rejected: %v", err)
	}
	if got := splitSpec.AgentImages["codex"]; got.Repository != "ghcr.io/lorelum/agent-platform/codex-assets" || got.Tag != "baseline-v2.15" {
		t.Fatalf("InspectWorker did not derive codex init-copy asset: %+v", splitSpec.AgentImages)
	}

	// Negative asset fabrication check: unmounted/mismatched codex-program image volume must not fabricate Codex assets.
	fakeClient, fakeCS := seedLiveWorker(t)
	fakeClient.manifest = manifest
	fakeDep, err := fakeCS.AppsV1().Deployments("agents").Get(ctx, "ctr-live", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fakeDep.Spec.Template.Spec.Volumes = append(fakeDep.Spec.Template.Spec.Volumes, corev1.Volume{
		Name:         "codex-program",
		VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: "ghcr.io/lorelum/agent-platform/codex-assets:baseline-v1.0"}},
	})
	if _, err := fakeCS.AppsV1().Deployments("agents").Update(ctx, fakeDep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := fakeClient.InspectWorker(ctx, "ctr-live"); !errors.Is(err, environment.ErrIncomplete) {
		t.Fatalf("unmounted program volume: got %v, want ErrIncomplete", err)
	}

	for _, tc := range []struct {
		name      string
		addState  bool
		addVolume bool
		addMount  bool
	}{
		{"full-mounts", true, true, true},
		{"state-volume-only", true, false, false},
		{"program-image-only", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, cs := seedLiveWorker(t)
			c.manifest = manifest
			dep, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-live", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			addSplitCodexAssets(dep)
			if tc.addState {
				dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{
					Name:         "agy-state",
					VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "original-agy"}},
				})
				dep.Spec.Template.Spec.Containers[0].VolumeMounts = append(dep.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
					Name:      "agy-state",
					MountPath: "/var/lib/agy-state",
				})
			}
			if tc.addVolume {
				dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{
					Name: "agy-program",
					VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{
						Reference: "ghcr.io/lorelum/agent-platform/agy-assets:baseline-v1.0",
					}},
				})
			}
			if tc.addMount {
				dep.Spec.Template.Spec.Containers[0].VolumeMounts = append(dep.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
					Name:      "agy-program",
					MountPath: "/opt/agents/agy",
					SubPath:   "opt/agent-assets/agy",
					ReadOnly:  true,
				})
			}
			if _, err := cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.InspectWorker(ctx, "ctr-live"); !errors.Is(err, environment.ErrIncomplete) {
				t.Fatalf("InspectWorker(%s) err = %v, want ErrIncomplete", tc.name, err)
			}
		})
	}
}

func boolPtr(v bool) *bool { return &v }
