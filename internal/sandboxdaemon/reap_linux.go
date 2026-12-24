//go:build linux

package sandboxdaemon

import (
	"os"
	"os/signal"
	"syscall"
)

// StartZombieReaper installs a non-blocking SIGCHLD reaper when running as container PID 1.
func StartZombieReaper(done <-chan struct{}) {
	if os.Getpid() != 1 {
		return
	}
	ch := make(chan os.Signal, 8)
	signal.Notify(ch, syscall.SIGCHLD)
	go func() {
		defer signal.Stop(ch)
		for {
			select {
			case <-done:
				return
			case <-ch:
				for {
					var ws syscall.WaitStatus
					pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
					if pid <= 0 || err != nil {
						break
					}
				}
			}
		}
	}()
}
