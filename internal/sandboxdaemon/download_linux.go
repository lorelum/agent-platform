package sandboxdaemon

import (
	"net/http"
	"os"
	"strings"
	"syscall"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

// Each open is relative to the previously pinned directory. os.Root by itself
// permits in-root symlinks, including ones substituted after an Lstat.
func openDownload(root *os.Root, path string) (*os.File, os.FileInfo, error) {
	current, err := root.Open(".")
	if err != nil {
		return nil, nil, err
	}
	for {
		part, rest, more := strings.Cut(path, "/")
		flags := syscall.O_RDONLY | syscall.O_CLOEXEC | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_NOCTTY
		if more {
			flags |= syscall.O_DIRECTORY
		}
		fd, err := syscall.Openat(int(current.Fd()), part, flags, 0)
		current.Close()
		if err != nil {
			switch err {
			case syscall.ELOOP, syscall.ENOTDIR, syscall.ENXIO:
				return nil, nil, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeUnsupportedFileType, "invalid file or parent type")
			default:
				return nil, nil, err
			}
		}
		current = os.NewFile(uintptr(fd), part)
		if !more {
			break
		}
		path = rest
	}
	info, err := current.Stat()
	if err != nil || !info.Mode().IsRegular() {
		current.Close()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeUnsupportedFileType, "expected regular file")
	}
	return current, info, nil
}
