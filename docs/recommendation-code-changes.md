# 推荐流重构代码改动

截至 2026-11-16。本次改动解决了一个跨会话的重复开销：Redis 会话队列已经能复用同一用户的排序结果，但不同会话在首屏或补池时召回同一视频，仍会重复查询 MySQL 并解析 `embedding_json`。现在，推荐服务通过可注入的向量读取接口复用视频向量，视频删除或向量重算后再逐层失效。

## 1. 向量缓存接在精排入口

公开接口 `POST /api/feed-queries` 在推荐场景下进入推荐服务。原有会话逻辑在首屏或预计本页读完后剩余不足 30 条候选时调用 `refill`，每批最多精排 200 条。普通翻页直接读取队列，出页前仍批量校验视频是否已发布。[会话与补池](../apps/api/internal/application/recommendation/session.go)

本次在 `Service` 中新增 `VideoVectorReader` 和 `WithVideoVectorReader`。默认读取器是原有仓储，API 开启缓存后注入 `vectorcache.Cache`。`rankCandidates` 仅在用户有兴趣向量时批量读取视频向量，空画像跳过这次 I/O，继续按热度和新鲜度打分。[接口与默认实现选择](../apps/api/internal/application/recommendation/model.go) · [精排调用](../apps/api/internal/application/recommendation/service.go) · [API 依赖注入](../apps/api/internal/interfaces/http/router/router.go)

## 2. 一批候选如何读取和回填

| 阶段 | 代码行为 |
| --- | --- |
| L1 命中或并发读取同一视频 | 每个 API 进程使用 Otter v2 的 `BulkGet`。命中直接返回已解码的向量；同一 ID 的重叠加载在访问 Redis 前合并，不同 ID 仍可组成批次。进程内去重使用 Otter 自身的机制。 |
| L2 命中 | 对 L1 缺失的 ID 发起 Redis `MGET`。每条值由 128 个小端 float64 组成，共 1,024 B。解码时校验长度和数值，长度错误、NaN 或无穷值按未命中处理。读取成功后由 Otter 填入 L1。 |
| 两级均未命中 | 用 `redislock` 按模型和视频 ID 获取 4 秒租约。取得租约后再次批读 L2，仍然缺失的 ID 合并为一次 SQL。回源 SQL 联结 `video` 并过滤发布状态，软删除后保留在向量表中的行不会被重新载入。 |
| 回填、等待与失败 | 通过 pipeline 提交逐键 Lua 脚本。脚本仅允许当前租约持有者写 L2 并释放租约，每个键独立选取约 4 小时 48 分至 7 小时 12 分的 TTL。未取得或已丢失租约的 ID 退避后重读；读取预算为 2 秒，Redis 错误或超时向上传递。数据库缺行或向量无效时保留缺失状态。 |

例如，读取方查到了旧向量，此时 worker 提交了新向量并删除数据键和租约。旧读取方稍后提交回填时，Lua 的 token 检查会拒绝写入，它必须重新读取。租约失效时两个 SQL 可能短暂重叠，真正写入 L2 的权限始终由 Redis 中的当前 token 决定。不同视频各自竞争租约，跨 key 的抢锁并发上限按评审决定暂缓。[缓存、编解码与回填脚本](../apps/api/internal/infra/vectorcache/cache.go) · [MySQL 回源查询](../apps/api/internal/infra/persistence/recommendation/gorm.go)

## 3. 删除和重算如何通知所有 API

1. **在业务事务中记录失效事件。** 作者删除继续使用已有的 `DELETE /api/videos/:videoId`。视频仓储的 `UpdateStatus` 只在状态实际变化时写入 `visibility_changed`，作者重复删除仍可成功。worker 的 `SaveVideoEmbedding` 在按 `video_id + model` 执行 upsert 的同一事务记录 `embedding_changed`。两个入口都写入新增的 `video_vector_invalidation_outbox` 表，随 GORM 迁移创建。[视频状态更新](../apps/api/internal/infra/persistence/video/gorm.go) · [向量写入](../apps/api/internal/infra/persistence/embedding/gorm.go) · [数据库迁移](../apps/api/internal/infra/persistence/migration/migration.go)
2. **提交后删除缓存。** `AfterVectorChange` 立即尝试投递。处理方用一条 Redis `DEL` 同时删除向量键和租约键，驱逐本机 L1，再向 RabbitMQ 的 `video.vector.invalidated` 发布事件。Redis 删除失败时仍驱逐可访问的本机条目。worker 复用这条写路径，自身无需分配 L1。[失效流程](../apps/api/internal/infra/vectorcache/runtime.go) · [worker 接入](../apps/api/cmd/worker/main.go)
3. **投递失败后可接管。** API 和 worker 的后台任务通过条件更新认领到期事件。认领 10 秒后可被接管，失败按指数退避；收到 RabbitMQ 发布确认后，按事件 ID 和认领次数删除已完成记录。数据库提交后进程退出，也能由其他实例继续投递。[outbox 认领与重试](../apps/api/internal/infra/persistence/vectoroutbox/outbox.go)
4. **每个 API 独立驱逐。** 开启 L1 的实例各自绑定一个独占、自动删除的队列，处理失效后确认消费。检测到订阅断开时，API 旁路 L1，直接走 L2 和租约路径；重新绑定成功后启用空的 Otter 实例，断线前的在途加载只能写入旧实例。数据库提交与各节点驱逐之间存在传播窗口，最终收敛依赖 Redis、消息代理和后台投递恢复运行。[广播与订阅生命周期](../apps/api/internal/infra/mq/vector_invalidation.go)

## 4. 启动配置与观测

部署范围为多个 API/worker 共享一套 MySQL、一个 **Standalone Redis** 逻辑库和同一 RabbitMQ vhost、video exchange。随仓配置如下。[配置文件](../apps/api/configs/config.yaml) · [配置结构](../apps/api/internal/infra/config/model.go)

```yaml
recommendation:
  require_shared_sessions: true
  vector_cache:
    enabled: true
    l1_max_entries: 10000
```

- **L1 容量**在 API 启动时读取，配置缺失或非正数时取 10,000。订阅就绪后创建空缓存，按实际访问填充；每个条目自写入起 2 分钟到期。将 `vector_cache.enabled` 设为 `false` 并重启 API，即可切回批量直读 MySQL。
- **共享会话**使其他 API 可以接续同一游标。要求共享会话或启用向量缓存时，若启动探测 Redis 失败，路由保留可重连客户端；Redis 不可用时健康检查返回 503。API 入口改用 `RegisterContext`，订阅和后台投递随进程上下文退出。[API 入口](../apps/api/cmd/dreamreel/main.go) · [Redis 客户端](../apps/api/internal/infra/redis/redis.go)
- **观测指标**覆盖两级缓存命中、租约尝试和等待、拒绝旧回填次数、订阅就绪状态与最老 outbox 积压时间。`dreamreel_vector_db_batch_size_count` 统计缓存回源的 SQL 批次，`dreamreel_recommendation_refill_seconds` 记录完整补池耗时。[缓存指标](../apps/api/internal/infra/vectorcache/metrics.go) · [推荐补池指标](../apps/api/internal/infra/metrics/metrics.go)

## 5. 回归测试与实测结果

| 验证层级 | 对应代码与结果 |
| --- | --- |
| 缓存单元测试 | 覆盖冷热混合批次、二进制与 TTL、两个缓存实例争用同一冷 key，以及旧租约回填被拒。同进程 50 个并发请求读取同一冷视频的用例断言只抢锁 1 次、回源 1 次。[缓存测试](../apps/api/internal/infra/vectorcache/cache_test.go) |
| 真实依赖联调 | 通过 MySQL、Redis 和 RabbitMQ 验证跨实例翻页、并发补池、向量重算后两份热 L1 均失效，以及非作者删除返回 403、作者重复删除返回 204。[链路测试](../apps/api/test/chain_audit_test.go) · [分页校验](../apps/api/test/recommendation_session_test.go) |
| 公开 Feed 接口 A/B | 2026-11-15 在实验室用同一 API 二进制切换向量缓存。1 万视频、4 并发、四轮热点预热测试中，触发补池的第 18 页 HTTP 请求 P95 从 **56.91 ms 降至 34.33 ms（降低 39.7%）**。额外各回放 5 次，实际执行的向量 SELECT 合计从 **5 次降至 0 次**。此计数仅覆盖向量查询。[补池压测脚本](../benchmarks/recommendation/refill_lab.py) · [逐请求样本与 SQL 计数](../benchmarks/recommendation/results/20261115-refill/samples.json) |
