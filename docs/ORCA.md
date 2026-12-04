# Orca 对标评估：agent-relay 的编排层与传输层升级

> 参考对象：[stablyai/orca](https://github.com/stablyai/orca)。
> 本文只讨论两类可迁移资产：
> 1. **编排层**：`src/shared/orchestration/` + `skill-guides/orchestration/`；
> 2. **中继层**：`cloud/packages/relay-contract/` + `cloud/apps/relay/`。
>
> 结论先行：agent-relay 采纳 Orca 的**工作单元（Run/Task DAG）、归属代际围栏、
> 存活证据、决策门、结构化回执**与**定向中继传输契约**；拒绝它的
> **Director/多 Cell 集群、Terraform Fence Broker、服务端接管 Git Worktree/PTY**。
> 传输继续是 HTTP+JSON+SSE，不引入 WebSocket/X25519。
>
> 本分支已实现 **Phase 0（本文 + ADR-0008/0009 + ROADMAP）** 与
> **Phase 1（Relay 传输韧性、定向 Hub、事件驱动投影）**、**Phase 2（Run + Task DAG）**、
> **Phase 3（Assignment 代际围栏/熔断/深度/三态存活/原子认领）**、
> **Phase 4（Decision Gate / 结构化回执 / 幂等重放）**、
> **Phase 5（指标、控制台视图、灰度与迁移策略）**。全部阶段在 `feat/orca-arch-upgrade` 完成。

## 1. Orca 是什么，不是什么

Orca 把“多个 agent 协作”拆成两层：

- **编排层**（orchestration）：Run 是工作聚合根；Task 是 DAG 节点；Dispatch 决定
  “谁有权做这件工作”；Assignment 用代际（generation）表达“现在归谁”；
  Decision Gate 在需要人批准时暂停租约；Liveness 用 `live / exited / unverifiable`
  三态表达“执行者还在不在”，而不是把“没消息”当成“死了”。
- **中继层**（relay）：cloud 侧的 relay 只负责把事件送到正确的连接；
  `relay-contract` 定义帧、关闭码、幂等与重连语义；执行环境（Git worktree、PTY、
  浏览器）留在执行侧。

agent-relay 是另一层基础设施：

- 多身份、异构运行时（Muse、Hermes、OpenClaw、自定义 bot），客户端可以只会 `curl`；
- 传输与治理优先：per-identity token、seq、ack、熔断、限流、审批、审计；
- 单二进制 + SQLite + Tailscale-first，自托管，没有“云端控制面”。

因此本次升级的原则是：**借 Orca 的“编排契约”和“中继传输契约”，
不借它的集群形态与执行环境托管。**

## 2. 架构对照

| 维度 | agent-relay 现状（Phase 1 前） | Orca | 本次结论 |
|---|---|---|---|
| 工作单元 | 单条 `messages`；`tickets` 是只读投影 | Run + Task DAG | **适配**：Ticket 升级为 Run 的投影，Phase 2 加 DAG |
| 任务依赖 | 无 | `messages.delivery_gate='deps_waiting'` | **采纳**（Phase 2 ✅） |
| 归属 | `tickets.assignee` + `ticket_assignments` 历史 | Dispatch 权威 + Assignment 代际 | **适配**：改派后按“最新活跃代际”鉴权 |
| 失败处理 | 熔断按线程消息量/时间窗 | 连续失败 3 次 → `circuit_broken` | **采纳**（Phase 3 ✅） |
| 委托深度 | 无显式上限 | 嵌套委托深度护栏 | **采纳**（Phase 3 ✅） |
| 存活 | presence 在线/离线 + lease | `live/exited/unverifiable` | **采纳**（Phase 3 ✅） |
| 人工决策 | `requires_approval` hold | Decision Gate + 租约暂停 | **适配**（Phase 4） |
| 错误回执 | `{ok:false,error}` 文本 | 结构化 code/effects/retryable/next_steps | **采纳**（Phase 4） |
| 推送 | `NotifyAll` 全局惊群 | 定向 relay 帧 | **采纳**（Phase 1，已实现） |
| 连接接管 | 每 peer 最多 N 条，无代际 | 单活连接 + 代际围栏 | **采纳**（Phase 1，已实现） |
| 慢客户端 | 无写超时 | 单帧写超时 | **采纳**（Phase 1，已实现） |
| 关停 | 直接 `Shutdown` | 先 DRAIN 再关闭 | **采纳**（Phase 1，已实现） |
| 接入防护 | 全局 rate limit | 预认证配额 | **采纳**（Phase 1，已实现） |
| 控制台实时性 | 轮询 | AdminHub 事件流 | **适配**（Phase 1，已实现） |
| 执行环境 | 外部助手自己管理 | Director 管理 worktree/PTY | **拒绝** |
| 集群 | 单二进制 | 多 Cell + Fence Broker | **拒绝** |
| 传输 | HTTP+JSON+SSE | WebSocket/X25519 | **拒绝替换** |

## 3. 采纳 / 适配 / 拒绝矩阵

### 3.1 采纳 / 适配

| 机制 | 决定 | 阶段 | 关键设计 |
|---|---|---|---|
| `Run` + `Task DAG` | **采纳** | Phase 2 ✅ | 新增 `runs` 与 `ticket_deps(ticket_id, depends_on_ticket_id, condition)`；`messages.delivery_gate` 取 `''\|deps_waiting\|deps_failed`，`tickets.deps_state` 取 `ready\|waiting_deps\|dep_failed`；只有依赖满足才进入投递视图。DAG 只做确定性判断，不引入 LLM。 |
| `Dispatch` 归属权威 + `ticket_assignments` 代际围栏 | **采纳** | Phase 3 ✅ | 当前 `guard.go` 校验静态 `task.Recipient`：改派后旧 assignee 仍被当成“收件人”，新 assignee 反而没有权限。改为查“该 Ticket 最新活跃 Assignment 的 assignee”，并用 `attempt_no`/`fence_epoch` 作为代际（`id` 仍可校验）；旧代际的 status/result/permission 一律 409 `assignment_fenced`。 |
| 连续失败熔断 | **采纳** | Phase 3 ✅ | 每个 Ticket 记录 `consecutive_failures`；同一 assignee 连续 3 次 `status=failed`（或等价终态）→ Ticket 进入 `circuit_broken`，停止自动重派，要求人介入。成功/ready 清零。与现有线程级 fuse 并存：fuse 防消息风暴，circuit 防“同一件工作反复失败”。 |
| 嵌套委托深度护栏 | **采纳** | Phase 3 ✅ | `tickets.depth` 从父 Ticket 继承 +1；超过 `max_delegation_depth`（默认 4）拒绝新 task，回执 `delegation_depth_exceeded`。避免 A→B→C→… 的无限转包。 |
| 三态存活证据 | **采纳** | Phase 3 ✅ | `liveness ∈ live\|exited\|unverifiable`。`live` 需要 presence/心跳/lease 证据；`exited` 需要明确终态；`unverifiable` 表示“静默超时，证据不足”。**绝不因静默超时盲目重派**：`unverifiable` 只提醒人/暂停租约，不自动换人。 |
| `Decision Gate` + 租约暂停/顺延 | **适配** | Phase 4 ✅ | 把现有 `requires_approval` hold 升级为 Ticket 级 gate：待批/待决期间 Assignment lease 暂停计时；批准后顺延剩余租约；拒绝则结束 Assignment 并保留证据。 |
| 结构化拒绝回执 + `next_action` | **采纳** | Phase 4 ✅ | 所有 4xx/409 返回 `{code, effects_applied, retryable, next_steps, data}`；`next_action` 是给 LLM 的下一步动作（如 `re_onboard`、`reassign`、`wait`、`escalate`）。保留现有 `error` 字段，旧客户端不受影响。 |
| 安全幂等重放 | **采纳** | Phase 4 ✅ | 写请求带 `Idempotency-Key`；命中已提交结果时返回原结果并加 `X-Idempotency-Replay: 1`。重放只在“同 actor + 同 key + 同 body hash”时成立，避免把别人的请求重放成自己的。 |
| 定向 `NotifyPeers` | **采纳** | Phase 1 ✅ | 直接消息只唤醒收件人 + 该线程的 open-ticket 订阅者；房间按成员唤醒；`*` 才广播。消除“一条私聊让全 fleet 重查数据库”的惊群。 |
| 连接代际围栏 `4409 SUPERSEDED` | **采纳** | Phase 1 ✅ | `exclusive=1` 订阅递增 peer generation；旧连接收到 `event: control` + `code=4409`，并从 Hub 摘除、释放 per-peer 配额。`stream_max_per_peer=1` 时独占重连不会误触 429。 |
| 单帧写超时 `4408` | **采纳** | Phase 1 ✅ | `stream_write_timeout_secs`（默认 10，0 关闭）为每次写数据帧/控制帧/`: ping` 设置 `SetWriteDeadline`；超时计入 `write_timeouts_total` 并断开。消息不丢：客户端重连按游标补。 |
| 优雅 `DRAINING 4503` | **采纳** | Phase 1 ✅ | `SIGINT/SIGTERM` 先 `Drain(2000)` 向所有流发 `4503`，等 200ms 让帧发出，再 `Shutdown`。`relay-tail` 按 `retry_ms` + 抖动重连。 |
| 预认证接入配额 | **采纳** | Phase 1 ✅ | 按源 IP 限制 `/register`、`/admin/login`、Bearer 鉴权阶段的并发数与 60s 失败数；只统计失败，合法请求绝不计数；超限 429 + `Retry-After`。 |
| 流式 `ScopeHead` FIFO | **采纳** | Phase 1 ✅ | `GET /messages/stream?mode=scope_head` 复用 `peer_read_watermarks` 与审批屏障；每个 scope 只推最老未 ack 的一条；连接内 `emitted` 去重；ack 后立即推进下一条。 |
| `AdminHub` + `/admin/events/stream` | **适配** | Phase 1 ✅ | 控制台专用 SSE：`message.created`、`message.acked`、`ticket.updated`、资源事件；独立上限与 Drain，不占 peer 流配额。 |
| `relay-tail` 读看门狗 + 全抖动退避 | **采纳** | Phase 1 ✅ | `--read-timeout`（默认 60s）用 `AfterFunc` 在服务端静默时关闭 body；任何行（含 `: ping`）重置。断线重连用 `[0.5×base, 1.5×base]` 全抖动，避免重启后的重连风暴。 |

### 3.2 拒绝

| 机制 | 决定 | 理由 |
|---|---|---|
| Director / 多 Cell 集群 | **拒绝** | agent-relay 的部署单元就是一个二进制 + 一个 SQLite。多 Cell 会引入控制面、跨 Cell 一致性与运维复杂度，违背自托管定位。 |
| Terraform Fence Broker | **拒绝** | 把“租约围栏”外包给 Terraform 状态机，等于把运行时正确性押在部署工具上。围栏必须在 store 的事务里。 |
| 服务端接管本地 Git Worktree / PTY | **拒绝** | 执行环境属于各 assistant runtime（Muse/Hermes/Claw/自定义）。relay 只记录 Assignment 元数据，不管理目录、进程、终端。 |
| WebSocket / X25519 替换 HTTP+JSON | **拒绝** | `curl`-native 是基线：每个能力都必须能被一条 `curl` 调通。SSE 已是单向推送的最小方案；加密由 TLS/反代负责，不在协议里再造一层。 |
| 服务端 LLM 判定接活（Eval） | **拒绝** | guard 必须确定性、可审计。需要主动判断时，用可选的 dispatcher peer（普通 assistant 身份），不把模型放进 relay 进程。 |
| 每 Run 一个内置执行 Session | **拒绝** | 同 worktree/PTY：relay 不拥有执行器生命周期。 |

## 4. 分阶段路线图（Phase 0–5）

| 阶段 | 内容 | 状态 |
|---|---|---|
| **Phase 0** | 本文 + ADR-0008（传输契约）+ ADR-0009（编排契约）+ ROADMAP §8 | ✅ 本分支 |
| **Phase 1** | Relay 传输韧性：CloseCode/ControlEvent、`NotifyPeers`、`exclusive` 代际围栏、单帧写超时、优雅 Drain、预认证配额、`ScopeHead` 流、AdminHub、`relay-tail` 看门狗/抖动/控制帧、事务化 permission 写入、批量投影 | ✅ 本分支 |
| **Phase 2** | Run + Task DAG：`runs`、`ticket_deps`、`messages.delivery_gate`、`tickets.deps_state`、DAG 环检测、依赖完成后的投递唤醒、Run/Ticket API | ✅ 本分支（含控制台 Runs/DAG 视图） |
| **Phase 3** | 归属与失败：Assignment `attempt_no`/`fence_epoch` 代际鉴权、`circuit_broken`、`max_delegation_depth`、三态 liveness、原子 claim/renew/abandon、过期 lease 的“只提醒不重派” | ✅ 本分支 |
| **Phase 4** | 决策与回执：Ticket 级 Decision Gate、租约暂停/顺延、结构化拒绝回执 + `next_action`、`Idempotency-Key` 安全重放 | ✅ 本分支 |
| **Phase 5** | 运维收口：传输/编排/回执/幂等指标、fleet 灰度顺序、迁移与弃用策略、控制台工作台/Run/健康视图 | ✅ 本分支 |

### Phase 2–5 的边界

- **只做确定性编排**：DAG 是否就绪、深度是否超限、是否连续失败，都由 SQL/Go 判定；
  不引入 LLM 评估、不引入外部工作流引擎。
- **消息仍是唯一写模型**：Run/Ticket 是投影；DAG/Assignment 的变更必须能由消息或
  显式 operator 命令重放出来。
- **协议 additive**：新字段/新端点默认关闭或可选；`protocol_version=1` 与
  `GET /messages/stream?for=X&since=Y` 永久保留。
- **执行环境不接管**：Assignment 只记录“谁负责”，不记录“在哪台机器、哪个目录”。
- **单二进制**：不引入新的常驻进程；后台 worker 仍随主进程启动。

## 5. 边界与失败模式

### 5.1 Phase 1（已实现）的边界

- Hub 是**单进程内存**：重启后所有流断开，客户端按 `since`/`Last-Event-ID` 或
  `scope_head` 水位重放；消息不会因为 Hub 丢失而丢。
- 写超时只断开**连接**，不删除消息；`write_timeouts_total` 是运维信号，不是投递失败。
- `Drain` 后新订阅返回 503 + `Retry-After: 2`；已建立的流收到 `4503` 后自行重连。
- `exclusive` 只保证“同一 peer 同时只有一条活跃流”；它不保证消息恰好一次。
- `scope_head` 是 at-least-once：连接内用 `emitted` 去重，重连后未 ack 的消息可能重发。
- 预认证失败窗口只统计**失败**：token 无效、admin 密码错误、register 失败；
  合法请求、协议版本 426、普通 4xx 业务错误不计数。
- `AdminHub` 事件是**尽力而为**：慢控制台丢事件，重连后重新拉取列表。
- 定向唤醒是**优化而非正确性**：订阅者每次唤醒都重查数据库；漏唤醒会在下一次
  心跳/重连时补上，不会让消息永久不可见。

### 5.2 Phase 2–5 的失败模式与对策

| 失败模式 | 对策 |
|---|---|
| DAG 环 | 建边时做环检测，拒绝并返回 `dag_cycle` |
| 依赖 Ticket 被取消 | 下游 `dep_failed` / `person/dep_failed`，不自动重派；人决定取消或改依赖 |
| 改派后旧 assignee 继续发 status | 代际围栏：非最新活跃 Assignment → 409 `assignment_fenced` |
| 同一工作反复失败 | 连续 3 次 → `circuit_broken`；只有人/新 Assignment 能复位 |
| 委托链无限套娃 | `max_delegation_depth` 硬上限；超限拒绝并提示升级给人 |
| 执行者静默超时 | `unverifiable`：暂停租约、提醒人；**不自动重派** |
| 待批期间租约到期 | Decision Gate 暂停计时；批准后按剩余时长顺延 |
| 客户端重试导致重复副作用 | `Idempotency-Key` + body hash；命中返回原结果并标记 replay |
| 旧客户端不认识新字段 | 所有新字段 additive；旧字段与旧端点保持语义不变 |

## 6. Phase 0–1 实现索引

### 6.1 Phase 0（文档）

- 本文：`docs/ORCA.md`
- 传输契约：`docs/adr/0008-relay-transport-contract-and-fencing.md`
- 编排契约：`docs/adr/0009-multi-agent-orchestration-and-fencing.md`
- 路线图：`docs/ROADMAP.md` §8

### 6.2 Phase 1–5（代码）

- 流契约与 Hub：`internal/stream/contract.go`、`internal/stream/stream.go`、
  `internal/stream/admin_hub.go`
- 预认证配额：`internal/gateway/admission.go`、`internal/config/config.go`
- SSE 升级：`internal/gateway/stream.go`（`mode=scope_head`、`exclusive`、写超时、
  `streamAlive` 三态关闭码、`/admin/events/stream`）
- 定向唤醒：`internal/gateway/gateway.go`（`notifyMessageTargets`/`notifyPeers`/
  `notifyWork`/`notifyAdminEvent`）、`rooms.go`、`resources.go`、`tickets.go`
- 健康视图：`internal/gateway/health.go`（`stream` 块）
- 优雅关停：`cmd/agent-relay/main.go`
- 接收端韧性：`cmd/relay-tail/main.go`（控制帧、看门狗、全抖动、新 flags）
- 事务化写入：`internal/store/store.go`（`InsertMessageWithPermission`）、
  `internal/queue/queue.go`
- 批量投影：`internal/store/assignments.go`、`subscriptions.go`、`policy.go`、
  `internal/work/projector.go`
- Phase 2/3：`internal/store/runs.go`（Run/DAG）、`internal/store/tickets.go`
  （failure/circuit/reopen/cancel）、`internal/store/assignments.go`
  （claim/renew/abandon/lease pause）、`internal/work/dag.go`（reconcile/liveness/
  run rollup）、`internal/gateway/runs.go`、`internal/gateway/tickets.go`
  （claim/renew/abandon/reopen/deps）、`internal/guard/fencing_test.go`、
  `internal/work/dag_test.go`、`internal/gateway/runs_tickets_test.go`
- Phase 4：`internal/store/tickets.go`（Decision Gate/租约暂停恢复）、
  `internal/store/idempotency.go`、`internal/work/projector.go`（gate 投影）、
  `internal/guard/guard.go`（decision_gate_pending + Rejection.Data）、
  `internal/gateway/receipts.go`、`internal/gateway/idempotency.go`、
  `internal/gateway/tickets.go`（decision-gate 路由）、`internal/retention/retention.go`
  （idempotency 过期清理）。
- Phase 5：`internal/gateway/health.go`（orchestration/idempotency/receipts）、
  `internal/gateway/gateway.go`（/admin/config 策略字段）、`internal/web/ui/js/work.js`、
  `internal/web/ui/js/system.js`、`internal/web/ui/index.html`（Runs/健康卡/决策按钮）、
  `internal/web/ui/_work-state.test.mjs`。
- 测试：`internal/stream/stream_test.go`、`internal/gateway/admission_test.go`、
  `internal/gateway/stream_test.go`、`internal/queue/queue_test.go`、
  `internal/work/projector_test.go`、`cmd/relay-tail/main_test.go`、
  `internal/store/decision_gate_test.go`、`internal/gateway/idempotency_test.go`、
  `internal/gateway/receipts_test.go`、`internal/retention/retention_test.go`。

### 6.3 兼容性承诺

- `protocol_version=1` 不变；`PromptVersion` 与 `internal/prompts/templates/*.tmpl`
  本阶段未改动。
- `GET /messages/stream?for=X&since=Y` 行为不变（默认 `mode=cursor`）。
- `stream_max_per_peer`、`stream_keepalive_secs` 语义不变；新增配置全部有默认值，
  `0` 表示关闭对应限制。
- `relay-tail` 默认行为向后兼容：`cursor` + `exclusive=1` + 60s 看门狗；
  旧服务端忽略未知查询参数。

## 7. 参考阅读

- Orca orchestration：`src/shared/orchestration/`、`skill-guides/orchestration/`
- Orca relay contract：`cloud/packages/relay-contract/`
- Orca relay app：`cloud/apps/relay/`
- 本仓库：`docs/DESIGN.md` §4.4b、`docs/SUPERAGENT.md`、ADR-0001、ADR-0008、ADR-0009


## 8. Fleet Rollout Order

Phase 0–5 keeps the same deployment unit (one binary + SQLite) and the same
protocol. A fleet rollout must still respect these ordering constraints:

1. **Server first.** Deploy `agent-relay`; the schema migration is idempotent and
   runs on boot. The new server still accepts old peers and old `relay-tail`
   binaries (`protocol_version=1`).
2. **Watch scripts second.** Only after `/health` reports the new
   `script_version` / `script_sha256`; nodes self-update through the existing
   `script_update` flow. Never push nodes before the server artifact exists.
3. **Receiver binary last.** `client_update` is keyed to `receiver_rev`; a
   server-only release does not nudge receivers. When `receiver_rev` changes,
   roll out in waves and keep the previous binary for rollback.
4. **Console/API clients may be updated at any time.** New response fields are
   additive; old clients ignore them.
5. **Verify between waves:** `/admin/health` (`stream`, `orchestration`,
   `idempotency`, `receipts`), `/health` (`script_sha256`), and a smoke
   `POST /messages` + `POST /ack` round trip.

Rollback order is the reverse: receiver binary, watch script, server. A server
rollback is safe for the additive Phase 4–5 schema because older code ignores
the new columns/tables; `idempotency_keys` rows can be pruned independently.

## 9. Rollback / Kill-Switches

| Knob | Effect | Safe rollback |
|---|---|---|
| `scripts_update_enabled=false` | Stops watch-script nudges; reporting/display continue | Restore true after fixing the artifact |
| `max_pre_auth_per_ip=0`, `max_pre_auth_fails_per_min=0` | Disables pre-auth admission limits | Restore documented defaults |
| `stream_write_timeout_secs=0` | Disables SSE per-frame write deadline | Restore under proxy/network issues |
| `max_dag_nodes=1`, `max_dag_edges=1` | Stops new DAG growth without code rollback | Restore after review |
| `max_dispatch_failures` | Circuit threshold; `POST /admin/tickets/{id}/reopen` clears a tripped circuit | Reopen is explicit and audited |
| `POST /admin/runs/{id}/cancel` | Closes a Run's open tickets and fails gated messages | Reopen individual tickets if needed |
| `Idempotency-Key` | Optional per request; absence preserves legacy behavior | Remove header / prune `idempotency_keys` |

Decision Gate rejection is terminal by design; rollback is an explicit
`POST /admin/tickets/{id}/reopen`, not a silent lease re-arm. Circuit-broken
tickets never auto-resume.

## 10. Migration / Deprecation Policy

- **Additive first:** new columns are `ALTER TABLE ... ADD COLUMN` with
  non-NULL defaults in both `internal/store/schema.sql` and
  `migrations/001_init.sql`; indexes are created after the ALTERs. Boot tolerates
  duplicate-column errors.
- **Never rewrite history:** `messages`, tickets and assignments are append-only
  where practical; Phase 4 stores `start_seq` so generation scoping does not
  depend on destructive edits.
- **Deprecation requires a protocol bump:** `protocol_version=1`,
  `GET /messages/stream?for=X&since=Y`, existing error `ok`/`error` fields and
  the legacy prompt flow stay until a deliberate protocol revision. Phase 4–5
  are additive: `decision_gate` fields, receipts, `Idempotency-Key`, and new
  health blocks.
- **Retention:** idempotency keys follow `message_ttl_days`; audit/agent logs and
  ended tickets keep their existing windows.
- **Docs first:** any future removal updates `docs/API.md`, `docs/CONFIG.md`,
  ADR-0008/0009, and the distribution prompt in the same change.
