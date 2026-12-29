//go:build !linux

package sandboxdaemon

import "os"

func openDownload(root *os.Root, path string) (*os.File, os.FileInfo, error) {
	return openRegularFileNoSymlink(root, path)
}
