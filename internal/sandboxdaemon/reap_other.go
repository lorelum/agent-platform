//go:build !linux

package sandboxdaemon

// StartZombieReaper is a no-op on non-Linux hosts (production daemon runs on Linux amd64).
func StartZombieReaper(_ <-chan struct{}) {}
