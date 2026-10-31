# ADR 0024: 原生知识与公共编排依赖边界

- **状态**：Accepted

## 设计

领域和目录总图以 [ADR 0033](./0033-domain-ownership-and-controlplane.md) 为准。environment 拥有常驻生命周期，execution 拥有临时生命周期；assembly 叶子拥有各装配政策，controlplane 只组织跨域用例。

`internal/native/{codex,omp,pi,paseo}` 解释原生配置、参数、发现、路径和加载语义，只接必要值，不依赖 HTTP、SQLite、client-go 或完整环境登记对象。Kubernetes adapter 只构造资源、挂载和准备后的投影，不解释 catalog、YAML 或 Pi CLI。

公共归档安全和实际文件存在性在受理边界验证；Pi 原生模块解释参数与引用要求，不把输入安全校验推迟到 Pod。TS 公共传输、Paseo 操作与 agent 专属确认分别归 `workers/ops-runtime/src` 的对应实现，不接管会话登记或任意命令。

程序资产与公共基座见 [ADR 0029](./0029-multi-agent-resident-environment.md)。不按源码目录建立额外服务、Go module、agent npm 包、动态注册或统一 Harness。

## 理由

不同运行生命周期不能靠同一接口抹平；原生知识隔离也不能突破技术适配边界。少量明确分支比无实际消费者的插件体系更易维护，只有真实能力才进入公共层。
