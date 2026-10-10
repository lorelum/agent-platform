// Package execpod 实现执行 Pod 里的两个可信组件（ADR 0020 决策 5）：init 容器
// `inputs`（接收并解包输入）与普通容器 `collector`（stop / collect / bundle / done）。
// 二者都是 CP 镜像的子命令，经 internal/execproto 的签名协议与 CP 通信。
//
// 配置只来自环境变量，非法即启动失败（fail-closed）。密钥只从文件读取，不记日志。
package execpod

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// 环境变量名（CP 渲染 Pod spec 时设置，#246）。
const (
	EnvKeyFile = "AP_EXEC_KEY_FILE" // 默认 /etc/ap-exec/key
	EnvRoot    = "AP_EXEC_ROOT"     // 默认 /work：workspace/session/inputs/logs 的父目录
	EnvListen  = "AP_EXEC_LISTEN"   // inputs 默认 :9000，collector 默认 :9001

	EnvInputMaxArchiveBytes = "AP_EXEC_INPUT_MAX_ARCHIVE_BYTES"
	EnvInputMaxEntries      = "AP_EXEC_INPUT_MAX_ENTRIES"
	EnvInputMaxFileBytes    = "AP_EXEC_INPUT_MAX_FILE_BYTES"
	EnvInputMaxTotalBytes   = "AP_EXEC_INPUT_MAX_TOTAL_BYTES"

	EnvTaskUID             = "AP_EXEC_TASK_UID"     // 必填，且不得为 0
	EnvCollectDirs         = "AP_EXEC_COLLECT_DIRS" // 必填，逗号分隔，相对 root
	EnvCollectExclude      = "AP_EXEC_COLLECT_EXCLUDE"
	EnvCollectMaxEntries   = "AP_EXEC_COLLECT_MAX_ENTRIES"
	EnvCollectMaxFileBytes = "AP_EXEC_COLLECT_MAX_FILE_BYTES"
	EnvCollectMaxTotal     = "AP_EXEC_COLLECT_MAX_TOTAL_BYTES"
)

const minKeyBytes = 32

// InputLimits 是输入包的限制（决策 2 的输入限制）。
type InputLimits struct {
	MaxArchiveBytes int64 // 压缩包（请求体）上限
	MaxEntries      int   // 条目数上限（文件 + 目录）
	MaxFileBytes    int64 // 单文件展开大小上限
	MaxTotalBytes   int64 // 总展开大小上限
}

// CollectLimits 是收集限制。超限整体拒绝，不截断。
type CollectLimits struct {
	MaxEntries   int   // 条目数上限（文件 + 目录）
	MaxFileBytes int64 // 单文件大小上限
	MaxTotal     int64 // 文件总大小上限
}

// DefaultInputLimits / DefaultCollectLimits 是环境变量未设置时的默认值。
var (
	DefaultInputLimits   = InputLimits{MaxArchiveBytes: 64 << 20, MaxEntries: 5000, MaxFileBytes: 64 << 20, MaxTotalBytes: 256 << 20}
	DefaultCollectLimits = CollectLimits{MaxEntries: 2000, MaxFileBytes: 8 << 20, MaxTotal: 32 << 20}
)

// InputsConfig 是 inputs 子命令配置。
type InputsConfig struct {
	Key    []byte
	Root   string
	Listen string
	Limits InputLimits
}

// CollectorConfig 是 collector 子命令配置。
type CollectorConfig struct {
	Key     []byte
	Root    string
	Listen  string
	TaskUID uint32
	Dirs    []string // 声明的候选目录（含 session、日志），相对 Root，互不嵌套
	Exclude []string // 排除路径（依赖映射目标），相对 Root
	Limits  CollectLimits
}

// InputsConfigFromEnv 从 getenv 加载并校验 inputs 配置。
func InputsConfigFromEnv(getenv func(string) string) (InputsConfig, error) {
	key, err := loadKey(getenv)
	if err != nil {
		return InputsConfig{}, err
	}
	cfg := InputsConfig{
		Key:    key,
		Root:   envOr(getenv, EnvRoot, "/work"),
		Listen: envOr(getenv, EnvListen, ":9000"),
		Limits: DefaultInputLimits,
	}
	var errs []error
	cfg.Limits.MaxArchiveBytes = positiveInt64(getenv, EnvInputMaxArchiveBytes, cfg.Limits.MaxArchiveBytes, &errs)
	cfg.Limits.MaxEntries = int(positiveInt64(getenv, EnvInputMaxEntries, int64(cfg.Limits.MaxEntries), &errs))
	cfg.Limits.MaxFileBytes = positiveInt64(getenv, EnvInputMaxFileBytes, cfg.Limits.MaxFileBytes, &errs)
	cfg.Limits.MaxTotalBytes = positiveInt64(getenv, EnvInputMaxTotalBytes, cfg.Limits.MaxTotalBytes, &errs)
	if err := errors.Join(errs...); err != nil {
		return InputsConfig{}, err
	}
	return cfg, nil
}

// CollectorConfigFromEnv 从 getenv 加载并校验 collector 配置。
func CollectorConfigFromEnv(getenv func(string) string) (CollectorConfig, error) {
	key, err := loadKey(getenv)
	if err != nil {
		return CollectorConfig{}, err
	}
	cfg := CollectorConfig{
		Key:    key,
		Root:   envOr(getenv, EnvRoot, "/work"),
		Listen: envOr(getenv, EnvListen, ":9001"),
		Limits: DefaultCollectLimits,
	}
	var errs []error
	uidStr := getenv(EnvTaskUID)
	uid, perr := strconv.ParseUint(uidStr, 10, 32)
	switch {
	case uidStr == "":
		errs = append(errs, fmt.Errorf("%s is required", EnvTaskUID))
	case perr != nil:
		errs = append(errs, fmt.Errorf("%s: %w", EnvTaskUID, perr))
	default:
		cfg.TaskUID = uint32(uid)
	}
	cfg.Limits.MaxEntries = int(positiveInt64(getenv, EnvCollectMaxEntries, int64(cfg.Limits.MaxEntries), &errs))
	cfg.Limits.MaxFileBytes = positiveInt64(getenv, EnvCollectMaxFileBytes, cfg.Limits.MaxFileBytes, &errs)
	cfg.Limits.MaxTotal = positiveInt64(getenv, EnvCollectMaxTotal, cfg.Limits.MaxTotal, &errs)
	cfg.Dirs = splitList(getenv(EnvCollectDirs))
	cfg.Exclude = splitList(getenv(EnvCollectExclude))
	if err := errors.Join(errs...); err != nil {
		return CollectorConfig{}, err
	}
	if err := cfg.Validate(); err != nil {
		return CollectorConfig{}, err
	}
	return cfg, nil
}

// Validate 校验 collector 配置不变量。
func (c CollectorConfig) Validate() error {
	if len(c.Key) < minKeyBytes {
		return fmt.Errorf("collector key must be at least %d bytes", minKeyBytes)
	}
	if c.TaskUID == 0 {
		// UID 0 即 collector 自身：stop 会杀掉自己与收集密钥的持有者。
		return errors.New("task UID must be non-zero")
	}
	if len(c.Dirs) == 0 {
		return fmt.Errorf("%s: at least one candidate directory is required", EnvCollectDirs)
	}
	for _, d := range c.Dirs {
		if err := validateRel(d); err != nil {
			return fmt.Errorf("candidate dir %q: %w", d, err)
		}
	}
	for _, e := range c.Exclude {
		if err := validateRel(e); err != nil {
			return fmt.Errorf("exclude path %q: %w", e, err)
		}
	}
	for i, a := range c.Dirs {
		for j, b := range c.Dirs {
			if i != j && (a == b || strings.HasPrefix(a, b+"/")) {
				return fmt.Errorf("candidate dirs overlap: %q and %q", a, b)
			}
		}
	}
	if c.Limits.MaxEntries <= 0 || c.Limits.MaxFileBytes <= 0 || c.Limits.MaxTotal <= 0 {
		return errors.New("collect limits must be positive")
	}
	return nil
}

// validateRel 要求干净的相对路径：非空、非绝对、无 "."/".."/空分量、无 NUL、UTF-8。
func validateRel(p string) error {
	if p == "" {
		return errors.New("empty path")
	}
	if strings.HasPrefix(p, "/") {
		return errors.New("absolute path")
	}
	if strings.ContainsRune(p, 0) {
		return errors.New("NUL in path")
	}
	for _, c := range strings.Split(p, "/") {
		if c == "" || c == "." || c == ".." {
			return errors.New("non-canonical or escaping path")
		}
	}
	return nil
}

func loadKey(getenv func(string) string) ([]byte, error) {
	path := envOr(getenv, EnvKeyFile, "/etc/ap-exec/key")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	b = bytes.TrimSpace(b)
	if len(b) < minKeyBytes {
		return nil, fmt.Errorf("key file %s: key shorter than %d bytes", path, minKeyBytes)
	}
	return b, nil
}

func envOr(getenv func(string) string, k, def string) string {
	if v := getenv(k); v != "" {
		return v
	}
	return def
}

func positiveInt64(getenv func(string) string, k string, def int64, errs *[]error) int64 {
	v := getenv(k)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		*errs = append(*errs, fmt.Errorf("%s: want positive integer, got %q", k, v))
		return def
	}
	return n
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
