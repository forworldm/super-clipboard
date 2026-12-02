# 静态审查修复实施记录

日期：2026-12-02。范围仅 `go-backend`；`src` 与其他 backend 未修改。本轮没有 Go 环境，按要求未编译、未运行测试、race、vet 或基准；以下内容记录实现与待验证断言。

## 实现与不变量

| 原发现 | 实现入口 | 改动 |
| --- | --- | --- |
| F01 / F02 | `api/upload_coordinator.go`、`api/uploads.go`、`repository/upload_transactions.go` | 应用实例持有可取消、计数持有者与等待者的协调器；同会话共享生命周期，不同索引并行、同索引串行；COMPLETE / 取消 / expiry / 重建独占。覆盖前事务删除旧回执，同一文件描述符 WriteAt + Sync 成功后才提交新回执。 |
| F03 / F07 | `storage/createfile.go`、`api/upload_files.go` | 新建使用 O_EXCL，最多重试 64 个时间戳候选；EEXIST 不授予覆盖或清理权。新建、发布、删除使用同一路径锁；孤儿枚举和历史目录清扫都须在 unlink 前查询当前会话与 clip 引用，不再 RemoveAll。 |
| F04 | `CompleteUploadWithClip`、`upload_recovery.go` | 创建 clip、stored quota、completed / clip_id / replay TTL 和 upload quota 释放同事务提交；不确定提交先回读，删除原来“文件存在就返回 201”的兜底。启动时在破坏性清理前恢复旧交付；多个引用、元数据不一致等歧义冻结并记录，不删除用户交付。 |
| F05 / F06 | `CreateOrGetUploadSessionWithQuota` | 幂等、会话数量、字节额度和 INSERT 同一短事务；磁盘探测在锁外，错误按 cap → quota → watermark 顺序处理。普通创建入口也自动预留；不得再另行 ReserveUploadQuota。 |
| F08 | `deadlineBody`、`uploadAdmission`、`config/config.go` | 真正的 HTTP 读取 deadline，每次读取刷新空闲时限并受总时限约束；全局 / 会话准入立即拒绝、不建立无限队列；取消和服务上下文退出会中断读取，归还许可并清理协调条目。 |
| F09 | PUT、`CountReceivedChunks` | 删除 PUT 前被丢弃的完整进度查询；默认响应不变；增加显式摘要模式与后续测量入口。 |
| F10 | `IncrementDownloads`、`claimDownload` | UPDATE 同时检查 owner、expiry、剩余次数，以 RowsAffected 领取资格；最后一次领取仍返回正文 / 成功结果。文件在路径保护下先打开再领取，发送时不持路径锁，清理不会让已领取的请求重新按路径打开失败。 |

所有慢 I/O 在 repository 全局互斥锁 / SQL 事务之外。锁顺序为会话 → 分片或路径 → 短数据库操作，不做共享锁升级。仅支持一个应用实例拥有一个数据目录；没有新增多进程共享目录支持。

## HTTP 与配置

新增环境变量（均要求正整数，零不能禁用）：

| 变量（均带 `SUPER_CLIPBOARD_` 前缀） | 默认值 | 上界 |
| --- | --- | --- |
| `UPLOAD_READ_IDLE_SECONDS` | 60 秒 | 86400 秒 |
| `UPLOAD_READ_TOTAL_SECONDS` | 300 秒 | 86400 秒 |
| `MAX_INFLIGHT_CHUNKS` | 64 | 65536 |
| `MAX_INFLIGHT_CHUNKS_PER_UPLOAD` | 4 | 65536 |

这些值是方案中的保守初值，没有经过压测。总时限同时覆盖准入成功后的协调等待；写响应最多保留 1 秒收尾宽限，并在成功取得进度快照后释放文件生命周期许可。超出准入上限返回 429，带 `Retry-After: 1`；读取超时在可写响应时返回 408；主动取消返回 409。标准 `net/http` 和当前 Unwrap 中间件支持实际连接 deadline；自定义宿主 / 中间件也需转发 ResponseController 能力。

默认 `PUT /api/uploads/{id}/chunks/{index}` 继续返回完整 `receivedChunks`。显式 `?progress=summary` 返回：

```json
{"progress":"summary","uploadId":"...","index":2,"receivedCount":3,"totalChunks":8,"complete":false}
```

摘要模式没有 `receivedChunks`，`index` 只确认本次成功索引。`receivedCount` 是并行请求中的一次观察；断点恢复仍用 GET 获取完整集合。不支持的进度模式返回 400，`progress=full` 等同默认模式。

文件下载、直链和显式 download 计数均领取一次资格。显式计数端点最后一次合法调用返回 200、`removed=true`，随后异步删除；原先在加到上限后拒绝这次合法调用的 410 行为已修正。拒绝领取不再发送正文。HEAD / Range / 条件响应沿用原有路由和 ServeContent 的处理顺序，没有新增“传输成功才计数”语义。

## 数据兼容与持久化

- 未更名已有文件，保留预分配单文件布局；数据库只增添引用路径索引，没有破坏性迁移。
- 保留 completed 会话的幂等键和短 TTL。删除其 clip 时只清空 completed 行的 `staged_path`，保留 clip_id 作为已交付但已删除的记录，避免旧幂等行长期占有已无配额的容器。
- 旧版本 active / completing 行若已存在唯一且元数据相符的 clip，恢复其关联；多 clip / 多会话引用或元数据不符时保护文件并记录，需人工核实归属。
- SQLite WAL 同步策略由 NORMAL 改为 FULL，覆盖“旧回执删除提交 → 原地改写”的持久化顺序；排他新建同步文件及 POSIX 目录。FULL 和每次重传的额外提交会增加写入成本，需要未来压测。
- Windows 只使用可移植文件同步，目录项刷新尚未实现；不承诺整机断电后的目录项持久性。普通 DB 重新打开或进程退出测试也不能证明硬件断电强一致。
- 旧二进制即使能读取 schema，仍会重新引入旧竞态；不要把 schema 兼容等同于安全回滚。

## 测试源码与待运行验收

已添加或调整：

- 协调等待取消、写者取消读者、条目回收、全局 / 单会话准入。
- 已有回执重传与 COMPLETE 的确定性屏障；同索引不同内容串行、不同索引并行；重传普通读取错误、短体、超长体、部分写与同步故障。
- DELETE / expiry 打断阻塞读取、初始化未发布时重放与清扫的交错。
- 真实 TCP 空闲首字节 / 中途停顿 / 持续滴流时限、服务上下文取消、正常 keep-alive 后续请求。
- 原子 INIT 相同幂等键、零字节会话上限、并发对账、INSERT / 水位失败回滚；配额损坏时不提交释放标志。
- 完成事务各发布阶段的 SQLite 触发器故障、旧版本 active / completing 半交付恢复与歧义保护。
- 默认 / 摘要响应、失败重传与容器重建进度；文本 / 文件直链及 owner 下载并发领取。
- 排他创建碰撞、重试耗尽、文件名长度保护；SQL 查询和进度编码基准。

静态校核采用本机已有 Tree-sitter Go 语法解析，检查源文件语法与导入使用线索，并核对 git diff 的空白与范围。它不进行类型检查，不执行 Go 源码，也不能证明新回归断言通过。Go / gofmt 不在 PATH，未执行官方格式工具。

获得 Go 环境后依次执行（本轮均未执行）：

```bash
cd go-backend
# 先对本轮实际改动的 Go 文件执行 gofmt -w。
go test ./internal/storage ./internal/repository ./internal/api ./internal/config ./internal/schemas
go test -race ./internal/storage ./internal/repository ./internal/api
go test ./...
go vet ./...
go test ./internal/repository -run '^$' -bench BenchmarkUploadProgressQueries -benchmem
go test ./internal/api -run '^$' -bench BenchmarkUploadProgressEncoding -benchmem
```

还需在旧库与文件副本上演练升级 / 重启，运行故障用例、真实连接测试与 race；分别记录 SQL 次数、COUNT / 列表扫描成本、编码分配与响应量。不把 SQL COUNT 宣称为 O(1)；没有测量前不增加派生计数状态，默认完整列表累计 O(N²) 响应仍然存在。

## 下次任务边界

本轮未读取或修改 `src`。下次处理前端修复 / 重构、摘要模式接入、429 退避及取消 / 重试用户体验；这不阻止当前默认完整进度协议继续工作。基准、Go 工具验收、真实断电及性能结论仍待具备环境后完成。

## 2026-12-03：复核与补修

本节记录后续复核。用户报告此前版本已在远端服务器编译、测试通过；本轮遵照要求不编译、不运行任何测试、race、vet 或基准。此前的远端结果不能代替本轮新增改动的验收。

### 两项额外修复的判断

- `0d407c1`：保留。真实 socket 超时可能附带连接 context 取消，不能让后者把 408 覆盖成 409；正常收尾设置立即到期的读取 deadline 则可能影响 net/http 的后台读取，破坏 keep-alive。这两处修正均有必要。新增回归锁定超时原因和正常收尾行为；本轮的取消竞态修复继续保留这些语义。
- `29bebb0`：保留。翻译函数参数声明为可选的 `Record<string, unknown>`，直接读取 `params.attempt` / `params.max` 不符合该类型契约。复用现有 `toUploadRetry` 的默认值和字段类型处理正确。本轮仅静态读取该修复及其 helper，没有修改前端。

### 三项补修

1. 共享上传路径：启动恢复在没有 clip 时也检查会话引用数量；歧义会话保持 `completing` 并在同一事务清除不可信回执，保留文件与配额。写入准备、回执发布、容器重建及两阶段完成统一拒绝其他会话或 clip 的引用，冲突映射为 409。若竞争引用后来过期，下一次恢复可以让唯一剩余会话回到 active，但必须重新上传全部分片；不会恢复旧回执。没有新增数据库状态或 schema。
2. 前置拒绝与慢 body：429、非法索引和非法进度模式共用拒绝入口。HTTP/1 明确关闭连接，并在关闭未读 body 前设置立即读取期限和短写入期限，避免自动 drain 持续占用连接；HTTP/2 仅关闭被拒绝的请求体，不设置连接读取期限或 `Connection: close`。保留原状态码、错误体及 `Retry-After: 1`。
3. 取消与刷新交错：读取期限设置完成后再次检查 context；若已取消，恢复立即期限且不进入底层 Read，避免覆盖取消协程的期限后继续阻塞。若配置期限本身已到，保留超时原因与 408。正常成功收尾继续只清除期限，不设置过期的读取 deadline。

隔离沿用既有 completing 的拒绝和过期清理策略，不自动判断冲突文件属于哪一方，也不删除被引用的文件。单实例独占数据目录的支持边界保持不变。

### 新增待执行回归

- `repository/upload_ownership_test.go`：四个事务入口拒绝共享路径；active / completing 遗留夹具恢复、重复恢复、数据库重开、竞争引用过期后旧回执仍不能用于交付；检查两类配额和 clip 数量。
- `api/uploads_ownership_test.go`：跨环境共用路径的 PUT、错误尺寸容器重建和 COMPLETE 拒绝；核对原文件字节、回执以及启动隔离后的行为。
- `api/uploads_rejection_test.go`：真实 TCP 只发送请求头、保持小 body 未发送，覆盖全局 / 会话 429 及两种参数拒绝；核对响应、Retry-After 和连接释放。另覆盖 HTTP/2 拒绝慢 body 后复用原连接请求 healthz。
- `api/upload_deadline_test.go`：确定性屏障固定“取消期限先设置、读取刷新后生效”的交错；超时与主动取消分类；刷新时发生配置超时；正常收尾不设置过期读取期限。

本轮只做源码、调用链、静态语法及差异检查：76 个 Go 文件的 Tree-sitter 解析未发现语法错误或疑似无用导入，差异空白检查通过。该检查不执行 Go 源码，也不进行 Go 类型检查；本机没有可用的 gofmt，未执行官方格式工具。未执行上述 Go 用例。未来应连同既有 `uploads_http_limits_test.go`、事务故障和上传集成用例运行，并单独执行 race；不能只依赖新增单元用例。
