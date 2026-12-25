//go:build linux && (amd64 || arm64)

package sandboxdaemon

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const renameNoReplace = 1

// renameDirNoReplace atomically renames oldName under oldParent to newName under newParent
// using Linux renameat2(RENAME_NOREPLACE) so an existing target (even an empty directory)
// is never replaced.
func renameDirNoReplace(oldParent *os.Root, oldName string, newParent *os.Root, newName string) error {
	oldDir, err := oldParent.Open(".")
	if err != nil {
		return err
	}
	defer oldDir.Close()

	newDir, err := newParent.Open(".")
	if err != nil {
		return err
	}
	defer newDir.Close()

	oldBytes, err := syscall.BytePtrFromString(oldName)
	if err != nil {
		return err
	}
	newBytes, err := syscall.BytePtrFromString(newName)
	if err != nil {
		return err
	}

	_, _, errno := syscall.Syscall6(
		sysRenameat2,
		oldDir.Fd(),
		uintptr(unsafe.Pointer(oldBytes)),
		newDir.Fd(),
		uintptr(unsafe.Pointer(newBytes)),
		renameNoReplace,
		0,
	)
	runtime.KeepAlive(oldDir)
	runtime.KeepAlive(newDir)
	runtime.KeepAlive(oldBytes)
	runtime.KeepAlive(newBytes)
	if errno == 0 {
		return nil
	}
	if errors.Is(errno, syscall.EEXIST) || errors.Is(errno, syscall.ENOTEMPTY) || errors.Is(errno, syscall.ENOTDIR) {
		return os.ErrExist
	}
	return errno
}

func syncDirRoot(root *os.Root, rel string) error {
	f, err := root.Open(rel)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
