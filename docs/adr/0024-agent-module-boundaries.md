# ADR 0024: 按运行形态编排，按 agent 隔离原生知识

- **状态**：Accepted（#276 已获维护者确认；迁移实施与验收由 #279、#280 分项跟踪）
- **日期**：2026-10-15
- **决策者**：项目维护者
- **关联**：#276、#275、#277；ADR 0018、0020、0023

## 背景

常驻交互已经收敛到 Paseo，但代码归属仍沿用 Codex 单 agent 阶段的结构：`internal/k8s/catalog.go` 解释 Codex catalog，`internal/lifecycle/lifecycle.go` 准备原生配置，公共 TS 运维包位于 `agents/codex/ops-runtime`。临时路径的 Pi 参数解释、文件检查和调用准备集中在 `internal/execution/service/call.go`，准入 Pod 又包含原生调用知识。

下一种常驻 agent 仍通过 Paseo 接入；临时路径预计只增加少量 agent。需要隔离原生知识，但没有动态插件、可替换交互后端或统一会话治理的需求。#275 的 Pod 保留保证是迁移的前置约束，不是本次重新设计的对象。

## 考虑的选项

### 选项 A：保留现有目录，只增加 agent 分支

改动最小，按需接入也可工作；但 catalog、CLI 和默认资产会继续散落在公共编排与集群构造中，公共运维包归 Codex 所有的误导也无法消除。后续每次适配都需重新辨认边界，因此不采用。

### 选项 B：公共编排按运行形态，原生知识按 agent

采用下面的布局与依赖方向。需要更新引用和镜像构建路径，但可以分常驻、临时迁移，保持运行契约不变。选择此方案。

### 选项 C：统一 Harness 接口与动态适配注册

可以统一入口，但当前两种生命周期并不相同，catalog 也不是所有 agent 的共同能力。接口与能力协商会先于真实消费者出现，故不采用。

## 决策

目标布局如下；只有迁移真实实现时才创建目录：

```text
internal/
  resident/               # 常驻生命周期、唤醒及恢复
  execution/              # 临时 service/environment/pod/protocol
  agents/
    codex/                # 原生配置、catalog、专属默认资产
    pi/                   # 原生参数、调用准备
  paseo/                  # 固定的常驻交互集成
  workerops/              # Go IPC 与运维连接管理
  k8s/                    # 集群资源操作、观察与集中专属拓扑
agents/
  codex/resident/          # 镜像、supervisor、锁文件、冒烟
  pi/execution/            # 镜像、launcher、wrapper、锁文件、冒烟
workers/
  ops-runtime/             # 公共 TS 运维，Codex 操作显式隔离
```

平台拥有资源、安全、运行事实；resident/execution 各自拥有生命周期。Agent 模块拥有原生配置、参数和调用准备，不依赖 HTTP、SQLite 实现或 client-go；调用方传入必要值，不将 storage 对象整体下沉。K8s 保留 client-go 边界，接收准备后的内容与调用要求，不解释 catalog 或 Pi CLI；专属卷与进程拓扑可在 K8s 内集中实现，不建设 manifest DSL。

Paseo 是固定公共集成。workerops 与 TS 运维包不接管 session，不允许任意命令。Codex catalog 操作保留为明确专属操作，不泛化成通用配置能力。公共归档安全和引用文件存在性检查仍在受理阶段执行；Pi 模块识别参数语义和引用要求，公共执行层验证实际输入，不把安全检查后移到 Pod。

### 迁移对应

| 当前来源 | 目标与责任 |
| --- | --- |
| `internal/lifecycle/` | `internal/resident/`；保留生命周期与恢复，抽出原生配置知识 |
| `internal/k8s/catalog.go`、Codex 默认配置/catalog 资产及生命周期中的原生内容准备 | `internal/agents/codex/`；解析、校验、渲染；K8s 仅投射准备后的内容 |
| `internal/k8s/renderer.go`、`defaults.go`、`templates/` 中常驻卷、挂载、初始化和进程拓扑 | 仍在 `internal/k8s/` 集中归属；区分平台资源操作和 Codex 专属拓扑，不强行全部移入 agent 包 |
| `internal/runtime/` | `internal/workerops/`；连接、IPC 与运维调用，原生格式知识归相应专属实现 |
| `agents/codex/ops-runtime/` | `workers/ops-runtime/`；公共传输/诊断和 Codex handler 明确分开 |
| `agents/codex/` 的其余运行资产 | `agents/codex/resident/`；不包含公共 TS 包 |
| `internal/execution/service/call.go` 的 Pi 参数解释、路径转换与调用准备 | `internal/agents/pi/`；公共归档检查留在 execution，错误向现有公开错误契约映射 |
| `internal/execution/environment/`、`internal/k8s/environment_admission.go`、`execution_pod.go` 中环境准备/探测 | 环境登记、digest 组合准入和快照仍归 execution；集群运行与挂载归 K8s；Pi 原生探测/调用要求归 agent 模块 |
| `agents/pi/` | `agents/pi/execution/`；保留自包含镜像构建方式 |

该表是职责迁移，不要求整文件机械搬移。`cmd`、HTTP、storage、网关、workerimage、web、ipc、openapi 和 deploy 不为对称迁移；Go module 与 npm 包边界不扩张。不创建 OMP 空目录或插件注册机制。

## 理由

这一划分隔离实际存在的 Codex/Pi 原生知识，同时保留两条生命周期的差异。只改包名不能解决 catalog 与 CLI 被公共层解释的问题；反过来，将全部 K8s 资源构造移进 agent 包又会突破 client-go 边界。明确这些归属比预建统一适配接口更符合当前接入规模。

## 代价 / 风险

### 正向影响

公共运维不再归 Codex 所有；后续适配可以沿已有职责增加实现，不需模仿 Codex catalog 或独立 app-server。

### 负向影响与接受的风险

源码、文档、测试和构建路径需要同步迁移。少量显式 agent 分支仍可保留；本决策不以零分支或全局统一接口为目标。

### 迁移 / 运营影响

#275 合入后，按常驻 #279、临时 #280 两个独立 issue 实施；可以在不重叠写集内并行，交叉接线由主会话统一集成，分别验证和合并。每项更新实际引用、Docker COPY/上下文、CI filter 和相关测试；公共 TS 包修改触发所有实际消费者镜像构建。不保留兼容空壳或双真源，过时测试删除或替换，但资源身份、安全与恢复断言保留。

迁移不改变 HTTP/IPC、DB schema、对象/PVC 名、镜像名、容器内路径、发布链或历史 `piArgs`/执行快照。需要这些变化时另行对齐。常驻验证覆盖原有资源可读性与 #275 非破坏性激活；临时验证覆盖受理拒绝、调用参数、准入与运行收集。镜像须构建并冒烟。回退通过对应 PR 的源码回退与既有发布流程完成，不新增数据迁移或自动重建。数据保留策略本身由 #277 处理。

本 ADR 补充 ADR 0018 的编排/会话边界和 ADR 0020 的临时执行职责，保留 ADR 0023 的拓扑及失败语义；历史目录描述作为历史记录保留，不改写旧 ADR。

## 何时重新评估

接入真实 agent 时发现原生知识无法在该边界内表达，或出现多个实际消费者需要同一种新能力时，依据具体差异重新评估。仅新增一种 agent 或出现相似文件名，不构成引入通用 Harness/动态注册的理由。
