package environment

// IPCSecretName is the owned authentication identity retained across recovery.
func IPCSecretName(containerID string) string { return containerID + "-ipc" }

// PaseoIdentitySecretName is the stable worker daemon identity, not shared content.
func PaseoIdentitySecretName(containerID string) string { return containerID + "-paseo-identity" }
