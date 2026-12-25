package sandboxdaemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Layout paths used by daemon self-checks.
type Layout struct {
	WorkRoot  string
	StateDir  string
	Staging   string
	Inputs    string
	Outputs   string
	Workspace string
}

// NewLayout derives canonical child paths beneath workRoot and stateDir.
func NewLayout(workRoot, stateDir string) Layout {
	return Layout{
		WorkRoot:  workRoot,
		StateDir:  stateDir,
		Staging:   filepath.Join(workRoot, ".staging"),
		Inputs:    filepath.Join(workRoot, "inputs"),
		Outputs:   filepath.Join(workRoot, "outputs"),
		Workspace: filepath.Join(workRoot, "workspace"),
	}
}

// CheckStartup verifies writable volumes, prepares internal subdirectories
// (.staging, inputs, outputs), and enforces that /work/workspace is NOT pre-created.
func (l Layout) CheckStartup() error {
	if l.WorkRoot == "" || l.StateDir == "" {
		return errors.New("sandboxdaemon: workRoot and stateDir are required")
	}
	if err := checkDirWritable(l.WorkRoot); err != nil {
		return fmt.Errorf("work root not writable: %w", err)
	}
	if err := checkDirWritable(l.StateDir); err != nil {
		return fmt.Errorf("state dir not writable: %w", err)
	}
	// Ensure required subdirs under /work exist and are writable.
	for _, dir := range []string{
		l.Staging, l.Inputs, l.Outputs,
		filepath.Join(l.WorkRoot, "bin"), filepath.Join(l.WorkRoot, "tools"), filepath.Join(l.WorkRoot, "cache"),
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("prepare %s: %w", filepath.Base(dir), err)
		}
		if err := checkDirWritable(dir); err != nil {
			return fmt.Errorf("%s not writable: %w", filepath.Base(dir), err)
		}
	}
	// /work/workspace MUST NOT be pre-created so A4's first directory upload can atomically rename into it.
	if _, err := os.Lstat(l.Workspace); err == nil {
		return errors.New("workspace directory must not be pre-created before startup")
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect workspace path: %w", err)
	}
	return nil
}

// CheckRuntimeWritable verifies /work, /work/.staging, and /run/ap-daemon remain
// writable during repeated GET /v1/ready probes without failing if /work/workspace
// was subsequently created by an upload or exec.
func (l Layout) CheckRuntimeWritable() error {
	for _, dir := range []string{l.WorkRoot, l.Staging, l.StateDir} {
		if err := checkDirWritable(dir); err != nil {
			return err
		}
	}
	return nil
}

func checkDirWritable(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("path is not a directory")
	}
	f, err := os.CreateTemp(dir, ".ap-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	closeErr := f.Close()
	removeErr := os.Remove(name)
	if closeErr != nil {
		return closeErr
	}
	return removeErr
}
