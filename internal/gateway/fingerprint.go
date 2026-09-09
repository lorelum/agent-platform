package gateway

import (
	"crypto/sha256"
	"fmt"
)

// KeyFingerprint 返回 key 的非可逆摘要，用于管理面展示与轮换对账：
// "sha256:<hex 前 8 位>…<hex 后 4 位>"（SHA-256 hex 恒为 64 字符，切分总是安全）。
// 与注入上游的值使用同一份原始字节（不 trim），保证运维看到的指纹即实际生效的 key。
func KeyFingerprint(key string) string {
	sum := sha256.Sum256([]byte(key))
	hex := fmt.Sprintf("%x", sum)
	return "sha256:" + hex[:8] + "…" + hex[len(hex)-4:]
}
