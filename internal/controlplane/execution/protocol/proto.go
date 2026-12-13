// Package protocol 定义 CP 与执行 Pod 内 inputs / collector 之间的签名协议
// （ADR 0020 决策 5/6）：CP → Pod 单向，每个请求与响应都用收集密钥做 HMAC 认证。
//
// 版本（决策 6）：请求带 HeaderVersion；首版只实现 ProtocolVersion 一个版本，
// 未知或缺失的版本直接拒绝，不做协商。出现第二个版本时再选择保持兼容，或先停止
// 受理并排空在途 execution 再升级 CP（运维手册）。
//
// 签名串（字段以 "\n" 连接，HMAC-SHA256，十六进制）：
//
//	请求： "req"  METHOD PATH ts sha256(body)
//	响应： "resp" PATH ts status sha256(body)
//
// ts 为 Unix 秒，由请求方选定并在响应中回显；响应签名因此同时绑定路径、时间戳、
// 状态码与体摘要。
package protocol

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ProtocolVersion 是当前唯一实现的协议版本。
const ProtocolVersion = 1

const (
	HeaderVersion   = "X-AP-Exec-Version"
	HeaderTimestamp = "X-AP-Exec-Ts"
	HeaderSignature = "X-AP-Exec-Sig"
)

// MaxClockSkew 是请求时间戳与接收方时钟允许的最大偏差（双向）。
const MaxClockSkew = 5 * time.Minute

// 端点路径。inputs 容器只提供 PathInputs；collector 提供其余四个。
const (
	PathInputs  = "/inputs"
	PathStop    = "/stop"
	PathCollect = "/collect"
	PathBundle  = "/bundle"
	PathDone    = "/done"
)

// 错误码（ErrorBody.Code）。同一 HTTP 状态下的不同拒绝原因可由 Code 区分。
const (
	CodeUnsupportedVersion = "unsupported_version"
	CodeUnauthorized       = "unauthorized"
	CodeBodyTooLarge       = "body_too_large"
	CodeNotFound           = "not_found"
	CodeInternal           = "internal"

	// collect 409。
	CodeProcessesAlive = "processes_alive"

	// collect 422（整体拒绝，不截断、不静默跳过）。
	CodeSymlink          = "symlink"
	CodeSpecialFile      = "special_file"
	CodeFileTooLarge     = "file_too_large"
	CodeTotalTooLarge    = "total_too_large"
	CodeTooManyFiles     = "too_many_files"
	CodeUnreadable       = "unreadable"
	CodeChanged          = "changed_during_collection"
	CodeManifestTooLarge = "manifest_too_large"

	// inputs 422。
	CodeBadArchive     = "bad_archive"
	CodePathEscape     = "path_escape"
	CodeLinkEntry      = "link_entry"
	CodeEntryType      = "entry_type"
	CodeTopDirNotAllow = "top_dir_not_allowed"
	CodeDuplicatePath  = "duplicate_path"
	CodeTooManyEntries = "too_many_entries"
	CodeEntryTooLarge  = "entry_too_large"
	CodePathTooLong    = "path_too_long"
	CodePathTooDeep    = "path_too_deep"
	CodeExpandedTooBig = "expanded_too_large"
	CodeWriteFailed    = "write_failed"
	CodeInputsReceived = "inputs_already_received"
	CodeBundleNotReady = "bundle_not_ready"
)

// ErrorBody 是所有非 2xx 响应的 JSON 体。
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"error"`
	// Detail 携带结构化诊断（如存活进程 PID、期望/实际摘要），可空。
	Detail map[string]any `json:"detail,omitempty"`
}

// InputsResponse 是 /inputs 成功响应。
type InputsResponse struct {
	Entries int   `json:"entries"`
	Bytes   int64 `json:"bytes"`
}

// StopResponse 是 /stop 成功响应。Remaining 非空表示 SIGKILL 轮次耗尽后仍有进程，
// CP 须以 kubelet 状态为准继续处理。
type StopResponse struct {
	Killed    int      `json:"killed"`
	Remaining []int    `json:"remaining"`
	Errors    []string `json:"errors,omitempty"`
}

// ManifestEntry 是 bundle 清单的一个常规文件。
type ManifestEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// CollectResponse 是 /collect 成功响应。
type CollectResponse struct {
	Files        []ManifestEntry `json:"files"`
	BundleSHA256 string          `json:"bundleSHA256"`
	BundleBytes  int64           `json:"bundleBytes"`
}

// 签名校验错误。
var (
	ErrUnsupportedVersion = errors.New("protocol: unsupported protocol version")
	ErrMissingSignature   = errors.New("protocol: missing signature or timestamp")
	ErrBadTimestamp       = errors.New("protocol: timestamp outside allowed window")
	ErrBadSignature       = errors.New("protocol: signature mismatch")
)

// BodyHash 返回 sha256(b) 的十六进制。
func BodyHash(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func mac(key []byte, parts ...string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(m.Sum(nil))
}

// SignRequest 计算请求签名。
func SignRequest(key []byte, method, path, ts string, body []byte) string {
	return mac(key, "req", method, path, ts, BodyHash(body))
}

// SignResponse 计算响应签名。
func SignResponse(key []byte, path, ts string, status int, body []byte) string {
	return mac(key, "resp", path, ts, strconv.Itoa(status), BodyHash(body))
}

// CheckVersion 校验协议版本字段；缺失、非数字、非 ProtocolVersion 都拒绝。
func CheckVersion(v string) error {
	n, err := strconv.Atoi(v)
	if err != nil || n != ProtocolVersion {
		return fmt.Errorf("%w: %q (supported: %d)", ErrUnsupportedVersion, v, ProtocolVersion)
	}
	return nil
}

// CheckTimestamp 校验 ts（Unix 秒）在 MaxClockSkew 窗口内。
func CheckTimestamp(ts string, now time.Time) error {
	if ts == "" {
		return ErrMissingSignature
	}
	t, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: unparsable", ErrBadTimestamp)
	}
	if now.Sub(time.Unix(t, 0)).Abs() > MaxClockSkew {
		return ErrBadTimestamp
	}
	return nil
}

// VerifyRequest 依次校验版本、时间戳窗口与请求签名（常量时间比较）。
func VerifyRequest(key []byte, now time.Time, version, method, path, ts, sig string, body []byte) error {
	if err := CheckVersion(version); err != nil {
		return err
	}
	if sig == "" {
		return ErrMissingSignature
	}
	if err := CheckTimestamp(ts, now); err != nil {
		return err
	}
	if !hmac.Equal([]byte(SignRequest(key, method, path, ts, body)), []byte(sig)) {
		return ErrBadSignature
	}
	return nil
}

// VerifyResponse 校验响应签名；ts 必须是请求发出时使用的时间戳。
func VerifyResponse(key []byte, path, ts, gotTS string, status int, body []byte, sig string) error {
	if sig == "" {
		return ErrMissingSignature
	}
	if gotTS != ts {
		return fmt.Errorf("%w: response timestamp %q != request %q", ErrBadSignature, gotTS, ts)
	}
	if !hmac.Equal([]byte(SignResponse(key, path, ts, status, body)), []byte(sig)) {
		return ErrBadSignature
	}
	return nil
}
