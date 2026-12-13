package github

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func requireMemoryFS(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("GitHub login requires dedicated memory volume at %s", path)
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return fmt.Errorf("inspect GitHub login filesystem: %w", err)
	}
	if stat.Type != unix.TMPFS_MAGIC {
		return fmt.Errorf("GitHub login volume %s must be tmpfs", path)
	}
	return nil
}
