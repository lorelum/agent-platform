//go:build !linux

package execpod

import "errors"

// platformSupported 为 false：collector 在非 Linux 上拒绝启动（fail-closed），
// 不会在缺少 O_NOFOLLOW 的平台上降级运行。
const platformSupported = false

const (
	oNoFollow  = 0
	oDirectory = 0
	oNonblock  = 0
)

// LinuxProcs 在非 Linux 上不可用。
type LinuxProcs struct{}

// NewLinuxProcs 返回总是失败的实现。
func NewLinuxProcs() *LinuxProcs { return &LinuxProcs{} }

var errNotLinux = errors.New("collector process control requires linux")

func (*LinuxProcs) UIDPIDs(uint32) ([]int, error) { return nil, errNotLinux }
func (*LinuxProcs) Kill(int) error                { return errNotLinux }
