// control-plane —— AgentPlatform 控制面服务入口（Go 化 P0 骨架）
//
// 当前为最小可 build 骨架：HTTP 服务 + /healthz 存活探针（对齐 openapi 契约）。
// 模块落地顺序见 docs/adr/0001-go-migration.md（P1 起 config/http/storage/k8s/lifecycle
// 逐模块填充 internal/）。
package main

import (
	"log"
	"net/http"
)

func main() {
	mux := http.NewServeMux()
	// /healthz 存活探针（契约 openapi.yaml getHealth：{status: ok}）
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
	})

	addr := ":8080"
	log.Printf("control-plane listening on %s", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}
