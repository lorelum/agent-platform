# ADR 0013: purge 真删资源与登记

- **状态**：Accepted

## 设计

purge 要求显式确认，并在删除前完成资源归属核查；清理 owned 资源、数据卷和专属身份后，单事务删除环境登记及其附属关系。共享模板和共享 GitHub 连接不归单 worker 所有，不随 purge 删除。

deleting 表示删除执行中或失败残留，可幂等重入完成收尾；不是永久墓碑。删除后名称和幂等键释放，后续 GET 不再返回该环境。审计目标为独立标识，删除登记不删除历史审计。

## 理由与恢复边界

不保留无消费者墓碑，也不增加 TTL 清扫或另一套名字唯一性规则。删除原生数据卷是不可逆操作，不承诺原生历史或活动任务恢复；DB Down 不重建已删数据。

当前行为与事务归属见 `internal/environment/`、`internal/adapters/sqlite/` 和 `internal/adapters/kubernetes/`，HTTP 确认及状态条件以 `contracts/http/control-plane.yaml` 为准。
