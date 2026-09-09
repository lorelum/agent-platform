package gateway

import (
	"os/exec"
	"strings"
	"testing"
)

// TestGatewayBinaryDependencyClosure —— ADR 0003 stdlib-only 的机器验证：
// 枚举 gateway 二进制的完整依赖闭包（go list -deps），只允许标准库与
// 本仓库模块。CI（ubuntu）与本测试共同守护，防止隐性引入第三方依赖
// （尤其经 internal/ 其他模块传导，如 client-go）。
func TestGatewayBinaryDependencyClosure(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("go 命令不可用: %v", err)
	}
	out, err := exec.Command(goBin, "list", "-deps", "github.com/lorelum/agent-platform/cmd/llm-gateway").Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	var bad []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		pkg := strings.TrimSpace(line)
		if pkg == "" || strings.HasPrefix(pkg, "github.com/lorelum/agent-platform") {
			continue
		}
		first := pkg
		if i := strings.IndexByte(pkg, '/'); i >= 0 {
			first = pkg[:i]
		}
		// 标准库包首段无点（net/http、fmt…）；带点的首段 = 第三方域名（golang.org/x 亦算）
		if strings.ContainsAny(first, ".") {
			bad = append(bad, pkg)
		}
	}
	if len(bad) > 0 {
		t.Fatalf("gateway 二进制依赖闭包含第三方包（违反 ADR 0003 stdlib-only）:\n%s", strings.Join(bad, "\n"))
	}
}
