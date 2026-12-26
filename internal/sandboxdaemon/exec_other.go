//go:build !linux

package sandboxdaemon

import (
	"errors"
	"os"
	"os/exec"
	"time"
)

var errExecUnsupportedOS = errors.New("sandbox exec requires linux")

func startExecProcess(_ *exec.Cmd) error {
	return errExecUnsupportedOS
}

func signalProcessGroup(_ int, _ bool) error {
	return errExecUnsupportedOS
}

func reapExitedChildren(int) {}

func reapProcessTree(_ int, _ time.Time) bool {
	return false
}

func extractWaitOutcome(_ *exec.Cmd, _ error) (*int, *int) {
	return nil, nil
}

func openLogFileNoBlock(root *os.Root, relPath string) (*os.File, error) {
	return root.OpenFile(relPath, os.O_RDONLY, 0)
}
