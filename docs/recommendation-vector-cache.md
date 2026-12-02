# 推荐流视频向量缓存

## 范围与现状

**部署范围：本方案仅适用于单实例 Redis（Standalone），Redis Cluster 不在本次设计与验收范围内。** API 和 worker 可以部署多个实例，共享同一个 Redis 实例。每个 API 进程维护自己的 L1，Redis 统一保存 L2 向量、回源租约和推荐会话。

首屏与 refill 每批最多打分 200 个候选。无画像时跳过向量 I/O；有画像时只对两级缓存均未命中的 ID 批量查 MySQL，在回源时解析 JSON。

后端已有 `DELETE /api/videos/:videoId`。接口鉴权，领域层校验作者，持久化层更新 `video.status`；成功返回 204，作者再次删除已经删除的视频仍成功。复用该接口。推荐会话出页时继续调用 `PublishedVideoIDs`，删除后已在队列中的视频也按数据库当前状态过滤。向量缓存只参与打分，不作为发布状态或授权依据。本方案不涉及其他 feed 的卡片、页缓存，也不重排已生成的会话队列。

## 组件与数据

| 层 | 选择 | 初始配置（待压测） |
| --- | --- | --- |
| L1 | 每个 API 进程一个 Otter v2.4.0 实例，使用 `BulkGet` 与 `ExpiryWriting` | 10,000 条、写入后 2 分钟到期；读取已解码的只读向量 |
| L2 | Redis string；key 示例 `rec:vec:v1:hash-ngram-v1:42:f64le` | 128 个 little-endian float64，1,024 B；每次成功回填为每个 key 独立抽取 `6h + Uniform[-72m, +72m]`，范围 4h48m～7h12m |
| 回源租约 | `github.com/bsm/redislock`；key 示例 `rec:vec:v1:hash-ngram-v1:42:load-lock` | 每个模型、视频一把短租约；数据和租约存放在同一 Redis 逻辑库 |
| 广播 | 复用 RabbitMQ 的 video topic exchange，新增 routing key `video.vector.invalidated` | 每个 API 进程独立绑定一个服务器命名、exclusive、auto-delete 队列 |
| 持久化 | MySQL 为权威源，在业务事务内追加失效 outbox | 后台投递至少一次，所有消费动作均可重复执行 |

缓存命名空间的 `v1` 是编码格式版本，`hash-ngram-v1` 是模型。L1 key 同样包含模型和视频 ID。解码时检查长度和非有限数值，保留合法零向量。缓存内的切片只读，所有权不明确时入缓存前复制。未来引入多模型或双格式灰度时，软删除需失效该视频的全部在用命名空间，可按部署维护的模型和格式清单直接生成 key。

## 写路径：DB 提交后删 L2，驱逐本机并广播

1. **在同一 MySQL 事务中更新业务数据并插入 outbox。** 对视频删除，在 `UpdateStatus` 的实际状态变更事务中记录；对 worker，在 `SaveVideoEmbedding` 的 upsert 事务中记录。事务回滚时两者都回滚。已删除的重试继续返回成功，首次变更的待投递记录仍可独立重试。审计直接写表的导入入口；当前导入新视频时创建向量，未来如覆盖已有 ID，须走同一事务契约。
2. **提交后立即尝试失效。** 用一条 Redis `DEL dataKey lockKey` 同时删除值和撤销当时的回源租约。随后驱逐发起进程的 L1（worker 若无 L1 则跳过），再向 RabbitMQ 发布失效事件。即使 Redis 故障，也先清理可访问的本机条目，保留 outbox 待重试。HTTP 删除只以 DB 与 outbox 的成功提交为准，提交后的快速投递有短超时。
3. **可靠重试。** 表 `bavideo_vector_invalidation_outbox` 以 `id` 标识事件。`next_attempt_at` 建有索引，同时表示下次可重试或可接管的时间。`attempts` 区分每次认领，防止旧持有者误确认。快速投递和后台 relay 均通过条件更新认领，在事务外访问 Redis 和 RabbitMQ。Redis 删除成功且收到 publisher confirm 后，relay 按事件 ID 和本次认领次数删除已完成的行。崩溃、超时或 nack 时退避重试，监控最老待投递事件年龄。重复 DEL 或晚到的旧事件最多驱逐已重建的新缓存，后续读取仍从当前权威数据重建。
4. **每个实例处理广播。** 事件携带 `event_id, model, video_id, cache_format, cause`，足以确定目标 key。消费者仅执行本地 `Invalidate`，成功后 ack；不再发布该事件，不再删除 L2。publisher confirm 只表示 broker 已接收，不表示每台 API 已驱逐。启动时先绑定队列，再启用 L1；运行中订阅断开则旁路 L1，重连时先恢复绑定，再切换到空的新 L1。切换时把新请求与旧缓存实例隔离，避免旧的在途加载重新填进新实例。订阅健康状态由每个 API 单独上报。

继续使用 RabbitMQ 是因为项目已部署 AMQP 并声明了 video exchange。绑定相同 routing key 的多个独立队列都能收到事件；把所有 API 作为同一队列的竞争消费者，只会唤醒其中一个。API 进程退出时本地缓存随之消失，专属队列也可释放。节点断线期间错过的失效，由重新接入时清空 L1 和写入后固定 TTL 收敛。

## 读路径：按 key 互斥，按批回源

1. 有画像时调用进程共享的 `Otter.BulkGet(ctx, ids, loader)`。按 `(model, video_id)` 合并重叠请求，合并点在访问 Redis 之前。同一 key 的在途加载覆盖读取 L2、申请租约、批量查库和回填的全过程，等待者共享向量或错误。不同 ID、部分重叠的候选批次仍由 bulk loader 处理，保留批量 I/O。[Otter v2.4.0 的 BulkGet 契约](https://github.com/maypok86/otter/blob/v2.4.0/cache.go#L286-L319)
2. 在共享 Redis 实例上用一次 `MGET` 读取本批待加载的 ID，仅为 L2 缺失或损坏的条目按 `(model, video_id)` 申请租约。
3. 把本轮取得的租约归为一组，**加锁后再批读一次 L2**。若前任刚完成回填，直接使用该结果并按 token 释放自己的租约。其余 ID 一次性查 MySQL 主库，用新的已提交视图读取。仓库 SQL 加 `JOIN video v ON v.id = ve.video_id AND v.status = 已发布`。这样软删除后仍留在 `video_embedding` 的行、以及迟到的发布事件生成的向量，都不能重新成为可读取的推荐向量。确认不存在时保持缺失，不做长期负缓存，不把数据库错误当成缺失。
4. 用 pipeline 提交每个 ID 的原子校验与回填脚本。使用 redislock 的独立随机 token 和空 metadata；脚本所比较的值须与锁库实际保存的完整 owner 值一致。通过所有权检查后才写值，写入与释放在同一个脚本里完成。DB 查询失败时调用库的 owner-checked Release。缺行或向量无效时，脚本校验 owner 后清除缓存值和租约。只有失效操作有权主动撤销某个 key 当前的租约。

```lua
-- KEYS[1] = data key, KEYS[2] = lease key
-- ARGV[1] = owner token, ARGV[2] = binary vector, ARGV[3] = randomized TTL in ms
if redis.call('GET', KEYS[2]) ~= ARGV[1] then
  return 0
end
redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
redis.call('DEL', KEYS[2])
return 1
```

5. **先完成自己持有的 ID，再等待别人的 ID**，避免两个重叠批次各拿一部分锁、互相等待。等待者在请求 deadline 内抖动退避、合批重读 L2，必要时重新竞选租约。被拒绝的旧 owner 丢弃该条 SQL 结果，不能交给 L1，也不能向 L2 无条件写入。超过请求预算仍未解决时，沿用现有 refill 失败可重试的行为。租约长度按 DB 查询、排队及回填的尾延迟设置；先约束工作 deadline 小于租期并留裕量，确需长任务时用库的 Refresh，在续租失败时取消工作。

例如 A 抢到 42 的锁并读到旧向量，B 随后提交新向量，删除 L2 和 42 的租约。即使 A 的 SQL 更晚返回，上面脚本也会拒绝旧 token；若 A 的回填先完成，B 随后的 DEL 会清除它。仅在回填写 `SET NX` 无法区分“从未缓存”和“刚被写请求删掉”，旧值会在后一种情况下被重新写入。

**保证边界。** 在单实例 Redis 正常运行且租约有效时，同一 key 由一个 owner 回源并具有回填权。租约过期、暂停或失效操作撤销租约后，SQL 可能短暂并行执行，原子校验只允许当前 owner 提交。Redis 出错且无法确认所有权时禁止回填；要优先保护 MySQL，默认让未解决的 refill 有界失败，避免所有实例同时绕过锁查库。TTL jitter 分散一批 key 的同时过期；单个热 key 过期时靠加载合并和租约保护。

## 冷启动与突发 miss

**同一进程、同一视频。** 例如 50 个请求在视频 42 的同一次冷加载完成前到达，L2 也为空。在没有失效、取消或重试时，Otter 只让一个加载者为 42 发起首次抢锁，另外 49 个在本机等待，不占 Redis 连接。正常 refill 入口直接使用 Otter 的按 key 合并能力，再包一层 `golang.org/x/sync/singleflight` 没有额外去重收益。尤其不要用 `Do(key, Obtain)` 单独包抢锁：它会把同一把锁返回给所有等待者，后续查库仍可能重复。若将来另设单 key 加载入口，应优先走同一个 Otter 实例；需要用 Go singleflight 单独实现时，闭包应返回完整加载结果，并覆盖回填结束。[Go singleflight 语义](https://pkg.go.dev/golang.org/x/sync/singleflight)

**大量不同视频。** 对同一 Pod、同一批重叠冷加载，若原本有 N 次首次抢锁、合并后有 U 个独立 key，则首次抢锁尝试减少 `1 - U/N`。每个 key 重叠两次可减少 50%，三次约 67%；全部唯一时减少 0%。跨 Pod、时间上不重叠的访问和租约重试分别计数。该比例只适用于首次抢锁尝试，Redis 连接由连接池复用，实际连接数、总命令数和 CPU 需要独立观测。

## 应用多实例部署条件

同一环境的 API 和 worker 使用同一 MySQL 权威库、Redis 逻辑库及 key 命名空间、RabbitMQ vhost 和 video exchange。API 进程各有独立 L1 和独立的失效订阅队列。推荐游标依赖的会话也必须放在共享 Redis 中，负载均衡器才能把同一会话的连续请求分发到任意健康实例。已有会话 Append 使用 Redis Lua 校验预期版本，两个实例并发补池时只有版本匹配的一次能追加成功，另一请求重新读取已提交的队列。

随仓配置开启 `recommendation.require_shared_sessions`。共享 Redis 暂时不可用时，API 保留连接客户端，`/health` 返回 503，共享游标不会切到本地会话。部署时将此端点用于就绪检查。MQ 订阅中断则旁路 L1，恢复后启用空缓存。各 relay 通过数据库条件更新认领，认领 10 秒后可接管，发送失败按退避时间重试。

## 配置与回滚

`apps/api/configs/config.yaml` 中的 `recommendation.vector_cache.enabled` 控制推荐读路径，`l1_max_entries` 在 API 启动时读取，默认 10,000。将 enabled 改为 false 后滚动重启 API，即可回退到批量直读数据库，同时保持共享会话和写端失效。灰度时先部署生产写端和 outbox，再给选定的 API 开缓存。监控 `dreamreel_vector_oldest_outbox_seconds`、`dreamreel_vector_subscription_ready` 与 `dreamreel_recommendation_refill_seconds` 可分别观察积压、L1 可用状态和补池耗时。

已有部署的 `.runtime/config.yaml` 会沿用原有设置。灰度时给相应 API 的实际配置加入以下内容并重启。每个进程在失效订阅就绪时创建空的 Otter 缓存，容量是上限，条目随真实读取填入。订阅旁路期间仍使用 Redis 租约，进程内的 Otter 合并随 L1 一起停用。

```yaml
recommendation:
  require_shared_sessions: true
  vector_cache:
    enabled: true
    l1_max_entries: 10000
```

`dreamreel_vector_lease_attempts_total` 计数每次应用侧抢锁尝试，包含重试。`dreamreel_vector_db_batch_size_count` 计数持有租约后实际发起的向量 SQL 批次。

在 `apps/api` 运行 `go test ./...` 执行常规测试。真实依赖的定向联调使用 `DREAMREEL_AUDIT_LIVE=1` 和 `go test ./test -run 'TestAuditLiveChains/(01_|13_|15_)' -count=1`。01 准备发布视频和账号，13 验证跨实例翻页，15 验证重算、删除和广播。测试会创建独立 MySQL 库、预留空 Redis 逻辑库、使用单独的 RabbitMQ 资源名并在结束后清理。

## 验收和上线

| 场景 | 应验证的结果 |
| --- | --- |
| 首屏强制走 API-A，持同一游标在 API-B 翻页；停 A 后继续翻页 | 会话在有效期内连续可读，无须会话粘滞；并发补池无重复追加。Redis 初始化失败的实例不会用本地会话接推荐流量 |
| 空画像、冷热混合批次 | 空画像零向量 I/O；仅 miss 的 ID 回源；固定输入下冷、热路径的 float64 分数一致 |
| 两个 API 并发、部分重叠的 200 个 ID | 健康租期内每个重叠冷 key 一名 owner，各批保留 SQL 批读；无互等，观察单次 refill 的锁请求成本 |
| 单 Pod，50 个请求重叠访问同一冷 key | 暂停首次加载直到等待者加入，再恢复；无重试、无失效时观察到一次首次抢锁、一次该 ID 的 DB 加载，所有成功请求返回一致的向量 |
| 读旧值后暂停，再删除或重算 | 撤销前完成的回填被删除，撤销后提交的旧 token 被拒；旧结果不会被回填进本机 L1 |
| 非作者删除、作者重复删除、删除时已有推荐游标 | 越权无状态变更、无失效事件；作者重试成功；删除提交之后重新做可见性校验的页面跳过该视频 |
| DB 提交后进程退出；Redis/MQ 不可用；confirm 后 relay 退出 | outbox 可恢复；重复/乱序投递不写旧值；失败不会撤销已提交的业务操作 |
| API 断订阅但进程存活；同一条失效投递两次 | 断线期间旁路 L1，重连后使用空缓存；重复驱逐幂等 |
| TTL 与租约异常 | 实际回填 TTL 每 key 独立、落在设定范围；旧 owner 失去租约后无法写入，也不会释放新 owner 的锁 |

灰度顺序建议为：先上线写端 outbox、失效处理、订阅恢复和按发布状态回源，再开启小流量缓存读；保留直读开关用于回滚。复用现有 k6 的 first 和 long/refill 场景，补充多进程重叠候选、无画像和故障注入。观测 refill P95/P99、每批回源 ID 数与 SQL 数、两级命中率、锁等待时间、失效后被拒的回填数、outbox 最老积压时间及 MQ 订阅状态。只有在依赖恢复并且 relay 和消费者持续运行时，失效才保证最终收敛；L1 的两分钟 TTL 不能单独作为 DB 提交后所有 API 实例完成失效的时限。

相关实现与规范见 [Otter BulkGet](https://pkg.go.dev/github.com/maypok86/otter/v2@v2.4.0#Cache.BulkGet)、[redislock](https://github.com/bsm/redislock)、[RabbitMQ 广播拓扑](https://www.rabbitmq.com/tutorials/tutorial-three-go)和 [RabbitMQ 发布确认与消费确认](https://www.rabbitmq.com/docs/confirms)。

## 实验室部署验证

2026-11-15 在 `target-wsl` 使用 Linux/amd64、Go 1.26.8、MySQL 8.4.13、单实例 Redis 8.0.5 和独立 RabbitMQ vhost。部署了两个 API 进程和一个 worker，均使用实际服务入口。测试创建的数据库、Redis、vhost 和进程在结束后清理。

| 验证项 | 观测结果 |
| --- | --- |
| 进程内合并 | 定向并发测试先阻塞回源，等同一 API 的 50 次读取全部遇到同一个 L1 miss，再放行。应用侧抢锁计数增加 1，向量仓库调用 1 次。两个 API 缓存对象并发读取同一冷 key 的用例也只回源 1 次。 |
| 发布、预热、重算 | worker 为 8 个视频生成真实向量。Redis 的每个值均为 1,024 B，本轮 8 个 TTL 分布于 17,481～24,771 秒。两个 API 预热后再查询，各命中 L1 8 次。worker 重算后，两个进程返回相同的新相似度。 |
| 订阅中断 | 主动关闭两个 API 在测试 vhost 的失效订阅连接。两个进程的订阅就绪指标都降为 0，仍能读取向量；重连后，重新读取的进程从 L2 加载了 8 个向量。 |
| 删除与分页接管 | 非作者删除返回 403，作者连续两次删除返回 204。L2 key 被删除，outbox 清空。停止发出首屏的 API 后，另一 API 接续原游标，两页合计返回剩余的 7 个视频，无重复。另有 450 条可见视频的定向联调覆盖跨实例补池。 |

### 热缓存对照

两组使用同一数据库、同一用户画像和同一组候选。新增的 200 个视频 ID 复用同一个 worker 生成的向量，每个 ID 独立缓存。两组均使用 Redis 保存会话，每个 HTTP 请求新建推荐会话，首屏返回 100 条，实际为 200 个候选打分。数据库直读组和启用向量缓存组各预热 10 次，再以单并发交替采样，各 60 次。下表为客户端观测到的完整 HTTP 请求耗时。

| 路径 | 中位数 | P95 | 额外回放 5 次的向量 SELECT |
| --- | ---: | ---: | ---: |
| MySQL 批量直读 | 19.43 ms | 20.47 ms | 5 |
| Otter L1 已预热 | 8.49 ms | 9.11 ms | 0 |

缓存组 60 次采样合计 12,000 次 L1 命中、0 次向量回源。SELECT 次数由独立 MySQL 的查询日志核对，延迟采样期间关闭查询日志。数据仅覆盖本机实验中的重复热点首屏，冷启动、候选分布和线上并发会影响收益。

最终代码通过 `go test ./...`、`go vet ./...`、三轮 `go test -race ./internal/infra/vectorcache`，以及上述真实依赖定向联调。本次部署测试可在实验机独立目录 `~/dreamreel-vector-UfSHcfJt` 下运行 `python3 -u smoke.py` 重复执行。
