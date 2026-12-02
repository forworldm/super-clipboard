# 上传成功后的会话保留窗口（保留时长 + 幂等重放）

分支：`w-dev` · 前置提交：`avoid chunk files`（分块直写预分配文件、数据库为唯一进度来源）
本文档记录四项审计/改动：配额一致性审查、purge 二次释放回归测试、成功会话保留行为测试、
以及成功后 `expires_at` 收缩并让幂等路径忽略 `expires_at`。

## 1. 当前配额与所有权生命周期

2026-12-02 更新：INIT 的幂等检查、数量门禁、字节预留与会话 INSERT 已合并为短事务；HTTP 不再调用 Reserve / Compensate 包围会话创建。容器创建失败通过所属会话的 CAS 归还预留；不得无条件删除碰撞路径。

COMPLETE 的最终事务 `CompleteUploadWithClip` 同时创建 clip、计入 stored quota、关联 completed / clip_id、缩短 replay TTL 并归还 upload quota。失败全部回滚，`FailComplete` 恢复 active 并保留回执与预留。

对账只按 `SUM(file_size) WHERE quota_released = 0`，包括 active 与 completing。`releaseQuotaTx` 同时检查会话标志与账本扣减的受影响行数；账本不足时整笔失败，不把释放标志单独提交。

文件清理在生命周期协调后，逐路径重新查询当前会话 / clip 引用；“行先落库、文件后创建”本身不足以证明旧快照清扫安全。删除 clip 时清空关联 completed 行的 staged_path，但保留幂等记录和 clip_id；已删除的交付不再保留无配额的文件所有权。

完整说明及待运行用例见 [实施记录](remediation-implementation-notes.md)。

## 2. purge 不会二次释放已成功会话的配额

`PurgeExpiredUploads` 无条件对受害者调用 `releaseQuotaTx`，正确性完全依赖行内 CAS：

```sql
UPDATE upload_sessions SET quota_released = 1 WHERE id = ? AND quota_released = 0
-- RowsAffected == 1 时才 reserved_bytes -= file_size
```

回归测试（两层，均使用“哨兵预留”使任何二次扣减可见）：

- repository：`TestPurgeExpiredCompletedUploadDoesNotReleaseQuotaTwice`
  —— 5000B 活跃哨兵 + 2048B 上传；complete 后账本 == 5000；强制过期后 purge，
  账本仍 == 5000；purge 后 `ReleaseUploadQuota` / `AbortUploadSession` 均为无操作，第二次 purge 无受害者。
- api：`TestPurgeAfterCompleteDoesNotReleaseQuotaTwice`
  —— 经 `completeUpload` → `purgeExpiredUploadsPeriodic()`，账本保持 1200B 哨兵；
  clip 行与 clip 文件在 purge 后仍可下载；删除 clip 只归还哨兵。

## 3. 成功会话被保留（客户端重试幂等）

成功会话**不再被使用**（clip 才是交付物），但**不删除**：它是 `(environment_id, request_id)`
的幂等凭据，客户端丢响应后重试必须拿到同一个 `uploadId` 与同一个 clip。测试：

- 既有：`TestCompleteIdempotencyAfterLostResponse`（丢失响应后 GET → complete 重放，不产生第二个 clip）。
- 新增：`TestCompletedSessionRetainedForIdempotentRetry`（api）逐条锁定：
  成功后行仍在（`status=completed`、`clip_id` 已写入、`quota_released=1`）；
  重放期内重试 init 得到同一 `uploadId`（200 而非 201）、GET 仍返回 `completed`、complete 仍返回原 clip；
  会话数/容器数始终为 1、账本为 0、clip 列表只有 1 条；purge 之后 clip 与文件存活、`requestId` 可被新上传复用。

## 4. 成功后 `expires_at` 收缩为短窗口；幂等路径不再读 `expires_at`

- 配置：`CompletedUploadTTLSeconds`（`SUPER_CLIPBOARD_UPLOAD_COMPLETED_TTL_SECONDS`，默认 **300s**），
  `EffectiveCompletedUploadTTL()` 会把它夹在 `[1s, EffectiveUploadTTL()]` 之间。
- `CompleteUploadWithClip` / `finishUploadTx` 在最终事务里执行
  `expires_at = min(now + CompletedUploadTTL, 原 expires_at)`：
  成功会话不再占用 24h 的 resume 窗口，行与 `(environment_id, request_id)` 槽位在几分钟内被清理。
- `UploadSession.AcceptsReplay(now)`：**`completed` 会话无条件可重放**（`expires_at` 只决定“何时删行”，
  不决定“重试怎么答”）；`active` / `completing` 仍按 resume TTL 判定过期。
  这样即便重试发生在窗口之后、worker 清理之前，也不会因为 `expires_at` 而开出第二个会话/第二份文件/第二个 clip。
- 应用点：`handleInitUpload`（幂等预检）、`loadActiveUpload`（GET/PUT/complete 的 404/410 判定）、
  `CreateOrGetUploadSessionWithQuota`（事务内优先幂等复用）。
- 测试：`TestCompletedUploadTTL`（config 边界）、`TestCompleteShortensSessionExpiry`、
  `TestAcceptsReplayIgnoresExpiryForCompletedSession`（repository）、
  `TestCompletedSessionRetainedForIdempotentRetry` 第 2~4 段（api，含“窗口已过但未 purge 仍重放”）。

## 5. 待重新执行的验收（本轮未运行）

```bash
cd go-backend
gofmt -l .
go vet ./...
go test ./... -race -count=2
```
