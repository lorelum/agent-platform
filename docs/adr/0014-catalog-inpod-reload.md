# ADR 0014: catalog 应用与资源重建分离

- **状态**：Accepted

## 设计

catalog 应用只改变配置投影并通过受限 IPC 执行原生目录刷新/reload，不替换 Pod、不重启共享 Paseo，不调用通用资源对拍来修改副本、Service 或程序组合。完整算法与有界结果见 [ADR 0030](./0030-targeted-codex-catalog-reload.md)。

文件 SHA-256 到位是原生操作的前置证据，不是最终采用证明。文件、目录与逐目标 reload 分别报告，超时/断线可能为 unknown；任何失败、旧 worker 不支持或缺证据均失败关闭、保留现场，不自动降级为 Pod 重建。

## 理由与边界

配置错误不应导致可写层丢失或扩大到其他 provider 的交互中断。镜像更新、wake 和用户显式重建仍属于独立资源操作，可能替换 Pod；配置应用不因此获得通用命令执行或会话治理权限。
