//go:build !linux || (!amd64 && !arm64)

package sandboxdaemon

import (
	"os"
	"path/filepath"
)

// renameDirNoReplace checks target non-existence via the confined os.Root before
// renaming on non-Linux hosts (e.g., Windows local test runs). Production Linux
// amd64/arm64 builds use atomic renameat2(RENAME_NOREPLACE) in rename_linux.go.
func renameDirNoReplace(oldParent *os.Root, oldName string, newParent *os.Root, newName string) error {
	if _, err := newParent.Lstat(newName); err == nil {
		return os.ErrExist
	} else if !os.IsNotExist(err) {
		return err
	}
	err := os.Rename(filepath.Join(oldParent.Name(), oldName), filepath.Join(newParent.Name(), newName))
	if err != nil && os.IsExist(err) {
		return os.ErrExist
	}
	return err
}

func syncDirRoot(root *os.Root, rel string) error {
	f, err := root.Open(rel)
	if err != nil {
		return err
	}
	defer f.Close()
	// Windows does not support fsync on directory handles.
	_ = f.Sync()
	return nil
}
