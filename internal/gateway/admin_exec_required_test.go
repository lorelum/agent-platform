package gateway

import "testing"

// AdminOptions.Exec 必填：缺失必须在构造时失败，而不是静默自建一个与 :8082 分叉的登记表。
func TestNewAdminPlaneRequiresSharedExecAuth(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewAdminPlane 缺 Exec 必须 panic（否则登记与 :8082 分叉，表现为随机 401）")
		}
	}()
	NewAdminPlane(nil, AdminOptions{})
}
