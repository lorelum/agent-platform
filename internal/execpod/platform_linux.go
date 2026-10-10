//go:build linux

package execpod

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"syscall"
)

// platformSupported：collector 依赖 /proc、kill(2) 与 O_NOFOLLOW，仅 Linux 实现。
const platformSupported = true

const (
	oNoFollow  = syscall.O_NOFOLLOW
	oDirectory = syscall.O_DIRECTORY
	oNonblock  = syscall.O_NONBLOCK
)

// LinuxProcs 是基于 /proc 的 Procs 实现。
type LinuxProcs struct {
	ProcRoot string // 默认 /proc；测试可指向伪造目录
	Self     int    // 排除的 PID，默认 os.Getpid()
	kill     func(pid int, sig syscall.Signal) error
}

// NewLinuxProcs 返回读取 /proc 的实现。
func NewLinuxProcs() *LinuxProcs { return &LinuxProcs{} }

func (p *LinuxProcs) UIDPIDs(uid uint32) ([]int, error) {
	root := p.ProcRoot
	if root == "" {
		root = "/proc"
	}
	self := p.Self
	if self == 0 {
		self = os.Getpid()
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", root, err)
	}
	var out []int
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, e.Name(), "status"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue // 枚举与读取之间退出
			}
			return nil, fmt.Errorf("read status of pid %d: %w", pid, err)
		}
		match, zombie := parseStatus(data, uid)
		if match && !zombie {
			out = append(out, pid)
		}
	}
	sort.Ints(out)
	return out, nil
}

// parseStatus 解析 /proc/<pid>/status：Uid 行的 real/effective/saved/fs 任一等于 uid
// 即视为任务进程；State 为 Z（僵尸，已无法执行代码，只待回收）单独标出。
func parseStatus(data []byte, uid uint32) (match, zombie bool) {
	want := strconv.FormatUint(uint64(uid), 10)
	for _, line := range bytes.Split(data, []byte("\n")) {
		switch {
		case bytes.HasPrefix(line, []byte("Uid:")):
			for _, f := range bytes.Fields(line)[1:] {
				if string(f) == want {
					match = true
				}
			}
		case bytes.HasPrefix(line, []byte("State:")):
			f := bytes.Fields(line)
			zombie = len(f) > 1 && string(f[1]) == "Z"
		}
	}
	return match, zombie
}

func (p *LinuxProcs) Kill(pid int) error {
	k := p.kill
	if k == nil {
		k = func(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }
	}
	if err := k(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
