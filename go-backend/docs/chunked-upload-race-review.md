# 分片上传并发模型与回归说明

更新日期：2026-12-02。当前模型为预分配单文件原地写入，不使用逐片临时文件 rename 或完成阶段组装。实现细节与未验收项见 [实施记录](remediation-implementation-notes.md) 和 [修复方案](static-review-remediation-plan.md)。

本轮仅完成后端源码和测试改动，未编译、未运行测试 / race / vet / 基准。旧文档关于 rename、分事务完成、无条件重置 completing，以及历史“全绿”的论证不构成本轮保证。

## 当前协调边界

| 操作 | 协调与提交规则 |
| --- | --- |
| INIT | 幂等键锁及预先分配的 upload ID 生命周期独占；会话、预留、上限事务提交；路径锁下 O_EXCL 新建，完成初始化前不放行重放 / PUT。 |
| PUT | 有限准入 → 共享生命周期 → 同索引独占 → 路径保护；旧回执先删除提交，再 WriteAt + 同描述符 Sync，最后发布回执。不同索引允许并行。 |
| COMPLETE | 独占生命周期，重新读取状态、检查容器、验证回执；最终事务同时提交 clip、配额转移、completed / clip_id / replay TTL。 |
| DELETE / expiry | 取消在途读取，等待共享持有者退出后短事务删行；路径锁下再次检查会话及 clip 引用才 unlink。 |
| orphan / legacy sweep | 先枚举候选，再按路径协调并查询当前引用；旧快照、`.part.` 名称或历史目录位置均不授权直接删除。 |
| startup | 先校正 upload 账本，再识别已交付 clip、恢复无歧义关联或冻结冲突，之后才执行破坏性清理。 |
| 下载 | 路径保护内打开文件并原子领取资格；释放路径锁后通过已打开描述符发送，最后一次合法领取正常返回。 |

repository 互斥锁只保护短事务，不能单独保护网络与 WriteAt。取消等待和条目回收同时统计持有者与等待者，避免同一 ID 被分配两套协调对象。锁顺序固定为会话 → 分片或路径 → repository；容器重建必须先释放共享许可，再以独占许可重新检查。

## 新增回归入口

- `uploads_safety_test.go`：已有回执的重传与完成交错、同 / 不同索引并行、失败覆盖、取消、重建、初始化发布与清扫。
- `upload_coordinator_test.go`：协调取消、公平等待、条目回收及准入边界。
- `uploads_http_limits_test.go`：真实 TCP 读取时限、服务上下文取消和 keep-alive。
- `upload_transactions_test.go` / `uploads_init_test.go`：事务故障、账本、会话上限、幂等、历史恢复与下载资格。
- `download_claim_test.go`：文本 / 文件直链及 owner 下载并发领取。
- `storage/createfile_test.go`：排他创建、碰撞重试、原所有者字节保护。

这些是待执行的断言，不是运行结果。普通 `go test -race` 只能辅助发现内存竞态，不能替代文件字节、回执、引用归属和账本断言；重启测试也不能替代真实断电验证。

## 支持边界

仅支持单个应用实例独占一个数据目录。标准 net/http 的 deadline 与当前 Unwrap 中间件负责打断读取；自定义宿主需要转发 ResponseController 能力。SQLite FULL 与目录同步的吞吐影响、Windows 目录项持久性和大规模 COUNT 成本仍待验证。前端 `src` 的修复 / 重构属于下次任务。
