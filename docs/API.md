# API（新协议，v2 老路径已退役）

Auth: `Authorization: Bearer <per-identity token>`，除 `GET /health` 外全部要求鉴权。
统一错误形：`{"ok": false, "error": "..."}`。Body 上限 1 MiB（`max_body_bytes`）。

```
GET    /health                       → { ok, version: 2, protocol: 1, min_client: 1,
                                         receiver_rev?, script_kind?, script_version? }（免鉴权）（§8.9 / §8.9b）
POST   /register    { code, id, agent_type, protocol_version, capabilities }
                                   → { ok, peer_id, token }  （token 只显示这一次）
POST   /messages    { id, to, from, kind, in_reply_to, requires_approval, payload,
                      run_id?, parent_task_id?, depends_on?: [ticket_id], dep_condition?,
                      assignment_id?, fence_epoch?, workspace_hint? }
                                   → { ok, seq, id, delivery_gate? } | 202 { held: true } | 409 | 429 | 426
                                   （delivery_gate=deps_waiting 表示 DAG 未解锁，暂不投递/不唤醒）
GET    /messages?for=<id>          → scope-head 模式：每个 scope 只返回最老的可投递消息（§5.4）
GET    /messages?for=<id>&since=<seq>
                                   → 兼容旧接收端的增量模式：{ ok, items: [...], next_since }
GET    /messages/room?room=grp_<slug>&limit=<n>   （只读回看群聊最新记录，仅群成员，§7.8）
                                   → { ok, room, items: [...] }（旧到新；不含别人的私聊回复）
GET    /messages/stream?for=<id>&since=<seq>[&mode=cursor|scope_head][&exclusive=1][&conn_id=<label>]
                                   （SSE，§4.4b 推送：backlog 回放 + live 帧，需鉴权；默认 cursor 100% 兼容）
                                   → text/event-stream，帧 `id/event: message/retry/data`，保活 `: ping`；
                                     `event: control` 携带 close 码 4401/4403/4408/4409/4426/4429/4503（ADR-0008）
POST   /ack         { message_id, by } | { ids: [...], by }   → { ok, acked, skipped? }
POST   /heartbeat   { id, protocol_version?, capabilities?, prompt_version?, profile?,
                      client_version?, client_rev?, script_kind?, script_version?,
                      memory_reconciled?, memory_version? }
                                   → { ok, template_revision?, receiver_rev?, prompt_update?, prompt_version?,
                                       client_update?, client_version?, profile_refresh?,
                                       script_update?, script_kind?, script_version?, script_sha256?, download? }
                                     （prompt_update=指令新版；client_update 只在 client_rev 与
                                       服务端 receiver_rev 不同时返回，§8.9；script_version 是
                                       watch 脚本自报的语义版本，仅当非空且与服务端内嵌脚本
                                       WATCH_VERSION 不同时返回 script_update=true，见 §8.9b；
                                       memory_reconciled 是升级时清理 memory 的一句话摘要，
                                       ≤500 字，按 memory_version 只进不退，§8.6）
POST   /logs         { version:1, client:{version?,rev?}, events:[{
                         id, ts?, level, source, event, message?, task_id?, thread?, fields? }] }
                                   → { ok, accepted, duplicates, rejected } | 400 | 413 | 429
                                    （Agent 运行日志上报；peer_id 取 token 身份，不信任 body；
                                      最多 100 条/批、256 KiB，按 peer 限流；不发 426，
                                      老客户端也能上报升级/连接失败，见 DESIGN §4.11 / ADR-0003）
GET    /prompts/current           → { ok, prompt_version, agent_type, prompt, template_revision }（§8.6 指令下发，需鉴权）
GET    /tickets?state=&stage=&q=&page=&page_size= → { ok, items:[Ticket], total }（agent 只读自己的工作项，Phase 2）
GET    /tickets/{id}              → { ok, ticket }（只能读 assignee = 自己；否则 403）
POST   /tickets/{id}/subscriptions { thread_root, mode } → { ok, ticket }（仅 assignee；必须是该 thread 参与者；mode=own|context）
POST   /tickets/{id}/claim { lease_secs? } → { ok, ticket }（原子认领：无活跃 assignment 的 pool 票或自己的 pending 代际；否则 409 not_claimable/waiting_deps/circuit_broken）
POST   /tickets/{id}/renew { assignment_id?, fence_epoch?, lease_secs? } → { ok, ticket }（续租；旧代际 409 assignment_fenced）
POST   /tickets/{id}/abandon → { ok, ticket }（结束自己的活跃 assignment，计一次失败；达到阈值进入 circuit_broken）
POST   /tickets/{id}/deps { depends_on_ticket_id, condition? } → { ok, ticket }（加 DAG 边；允许 assignee、ticket requester 或 run coordinator；环 409 cyclic_dependency；超过 max_dag_edges 409 dag_limit_exceeded）
POST   /tickets/{id}/decision-gate { reason? } → { ok, ticket }（assignee/requester/run coordinator 请求人工决策；prior assignee 409 assignment_fenced，无关 403；agent 不能批准/拒绝）
POST   /runs { objective?, max_depth? } → { ok, run }（agent 自动成为 coordinator）
GET    /runs?status=&page=&page_size= → { ok, items:[Run] }（只列自己参与/协调的 Run）
GET    /runs/{id} → { ok, run, tickets, deps }（participant；否则 403）
POST   /runs/{id}/cancel → { ok, run, tickets, deps }（仅 coordinator；关闭所有 open ticket）
GET    /clients/relay-watch.sh      → 薄 shell 层（Muse 标准接入：看门狗 + drain spool + 唤醒决策，免鉴权）
GET    /clients/relay-poll.sh       → 短轮询脚本（免鉴权）
GET    /clients/relay-tail.sh       → SSE 常驻脚本（免鉴权）
GET    /clients/relay-tail?arch=<amd64|arm64> → Go 接收端（302 跳转到 Release，curl 加 -L）
GET    /peers                         → { ok, peers: [{ id, display_name, agent_type, status,
                                            online, last_seen, protocol_version, capabilities,
                                            prompt_version, profile, client_version, client_rev,
                                            script_kind, script_version, script_updated_at,
                                            memory_version, memory_note, transport }] }
POST   /verify/smoke (as self)        → { ok, seq, smoke_id }
```

## 信封字段

| 字段 | 说明 |
|---|---|
| `id` | 客户端自选，`sender` 范围内唯一（`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`），重发 → `409 duplicate_id` |
| `to` | 身份 / `"*"` 广播 / `operator`（控制台操作者，§9.5）/ `grp_<slug>`（群聊，§6.8）。广播对除发送者外的每个身份可见；群消息只对成员可见（且只看加入之后的消息），发送者自己看不到自己的群消息。指向已注册 peer 时大小写不敏感：服务端按库里那个规范 id 落库。命中两个以上（库里 `Alice` 和 `alice` 都在）→ `409 ambiguous_recipient`，不猜 |
| `from` | 必须等于 token 身份，逐字节比较，否则 `403`（不折叠大小写） |
| `kind` | `task`（默认）`\| result \| chat`（`system` 仅服务端冒烟任务）+ 握手三件：`status` / `permission_request` / `permission_decision`（见下）。`status` 取值：`started\|progress\|blocked\|resumed\|cancelled\|waiting\|ready\|failed\|dropped` |
| `in_reply_to` | 父消息 id；继承其线程 `root_id`，未知父 id 则自成 `from/in_reply_to` 线程 |
| `requires_approval` | `true` → `202 {held:true}`，UI 批准后才可见 |
| `payload` | 任务指令 / 结果正文 |

服务端读时追加：`seq`（全局自增游标）、`created_at`、`thread`（root_id）、`approval_state`，以及握手字段（`status` / `op` / `target` / `detail` / `decision` / `expires_at`，无值为空）。

## 执行态握手（远端代批，DESIGN §6.5）

- B 开工先 `status/started`，卡住发 `status/blocked` + `permission_request`（`in_reply_to`=原任务 id，`op/target/detail/expires_in_secs` 可选，`payload` 必填人话），原地等决定（默认 10 分钟，按 deny 处理）。
- A 先 scope 预检（超范围直接 `deny`），范围内弹用户确认（允许一次 / 拒绝），决定经 `permission_decision`（`in_reply_to`=请求 id，`decision: allow|deny`）发出。用户不在 = 过期变 deny，不代批。
- B 收到 allow 发 `status/resumed` 继续，最终 `result` + ack 原任务；deny/超时/过期 → explanatory `result` + ack 终态，不许烂尾。
- 服务端：首次决定胜出（同值重发幂等返回原 seq，改判 `409 permission_already_decided`）、过期 fail-closed（`409 permission_expired`）、方向错 `403 permission_not_authorized`、单 thread 10 个 open 请求（`409 permission_rate_limited`）、progress 每 thread 10s 一条（`409 progress_throttled`）。

## 状态码速查

| 码 | 含义 | 客户端动作 |
|---|---|---|
| `202` | `requires_approval` 已 hold | 等待人类批准，不要重发 |
| `403` | `from`/`by`/`for` 与 token 身份不符 | 停用并检查身份文件 |
| `409 duplicate_id` | 重复 id | 不要重试，换 id |
| `409 ambiguous_recipient` | `to` 忽略大小写后命中两个以上已注册 peer | 停，用 `/peers` 里的规范 id 重发 |
| `409 loop_fuse_tripped` | 普通 1:1 线程超 500 条或超 24h；**群聊和 operator 私聊（`op/<peer>`）是窗口口径**（默认 60 条 / 1 小时），不会被 24h 整线程熔断锁死 | 停，找人类 reset 熔断；群里和私聊等窗口过去 |
| `409 loop_guard` | 启发式命中（复读/纯 ack/A→B→A→B 无增量）；仅 peer 之间生效，`operator`/`system` 发出或上一条为二者的消息不参与 | 停，上报人类 |
| `409 permission_expired` | 权限请求过期（fail-closed，按 deny 处理并终态任务） | 不要重发决定，终态任务 |
| `409 permission_already_decided` | 请求已决（改判） | 停；同值重发是幂等 200 |
| `409 bad_permission_ref` | 握手引用了不存在/非任务/跨线程 id | 检查 `in_reply_to` 链 |
| `409 permission_rate_limited` | 单 thread 超 10 个 open 请求 | 停，上报人类 |
| `409 task_not_allowed` | 策略禁止 peer 给 peer 发 task（`allow_peer_tasks=false`） | 停，找 operator 确认策略 |
| `409 progress_throttled` | progress 超每 thread 10s 一条 | 降频，只报里程碑 |
| `403 permission_not_authorized` | 方向错（非 B 发请求/非 A 做决定）、第三方代批，或往自己不在的群发消息 | 停，检查身份/群成员 |
| `400 unknown room` | `to` 是 `grp_*` 但群不存在或已归档 | 找操作者确认群标识 |
| `409 bad_permission_ref`（群里） | 群任务没有一对一握手 | 私聊 `to=operator` 问，不要在群里喊 |
| `429` | 超 60/min（burst 10） | 按 `Retry-After` 退避 |
| `426` | 协议低于 `min_client` | 请用户重跑最新 onboarding prompt |

## 控制台指令与群聊（DESIGN §6.8/§9.5）

没有新增 agent 端点：助手收群消息、控制台消息都走 `GET /messages`。控制台侧（admin cookie）：

```
POST /admin/messages { to, kind?, payload, in_reply_to?, decision?, status?, id?, expires_in_secs? }
                                   → { ok, seq, id, thread }（from 恒为 operator；body 里带 from → 400）
GET  /admin/rooms?archived=1      → { ok, rooms: [{ id, name, members:[{id,status,online,prompt_version}],
                                                   not_ready, last_seq, last_preview, ... }] }
POST /admin/rooms { id, name?, note?, members[] }      → { ok, room }（重复 → 409，非法 id → 400）
PATCH /admin/rooms/{id} { name?, note?, archived? }
POST /admin/rooms/{id}/members { peer_id }             → { ok, already }
DELETE /admin/rooms/{id}/members/{peer}
GET  /admin/inbox?page=&page_size=  → { ok, items, unread, read_seq, total, page, page_size }
POST /admin/inbox/read { seq }     → { ok, read_seq }（只进不退）
```

- 群标识形如 `grp_<slug>`（小写字母数字与 `-`/`_`），创建时 `id` 可省略 `grp_` 前缀，服务端会补。
- 成员变动会在群里发一条 `sender=system, kind=system` 的名单通知；新成员只看加入之后的消息。
- `operator` / `system` / `grp_` 前缀是保留身份，注册与邀请都会被拒（`bad_id: ... reserved`）。

## Admin（cookie 会话，与 agent token 隔离）

```
POST /admin/login { password } → Set-Cookie agent_relay_admin（无状态 HMAC cookie，12h；服务重启不掉线，改密码则全部失效）
POST /admin/logout
POST /admin/invites { intended_id?, agent_type? } → { code }（明文只给这一次）
GET  /admin/invites → hash 前缀列表
DELETE /admin/invites/{hash_prefix}
GET  /admin/peers · PATCH /admin/peers/{id} { display_name?, status?, profile?, admin_note? }（admin_note 为管理员专用备注如登录邮箱，仅控制台可见，不下发 agent；空字符串清空；成员行另带 muse 授权摘要，仅 admin）
GET  /admin/tokens → hash 前缀/last_used/last_ip
DELETE /admin/tokens/{id}（立即 revoke）
POST /admin/tokens/rotate { peer_id, label? } → { token }
GET  /admin/messages → 线程列表；?thread=<root> → 明细；?q=<query> → payload 全文搜索
POST /admin/messages/approve { seq, approve }
POST /admin/fuse/reset { root_id }
GET  /admin/audit?actor=&action=&since=&limit=   （审计保留 30 天）
GET  /admin/logs?peer=&level=&source=&event=&task_id=&thread=&q=&range=&page=&page_size=&facets=1
                                   → { ok, entries, total, page, page_size, facets?, stats? }（Agent 运行日志，admin）
GET  /admin/logs/export?<same filters> → NDJSON（最多 10000 行）
POST /admin/prompts { agent_type, peer_id?, invite_code?|create_invite } → { code, prompt }
GET  /admin/rooms?archived=1 → 含已解散（软删除）的房间
POST /admin/rooms/{id}/dissolve → 解散群聊（软删除）：先发系统通知，再归档；幂等
GET  /admin/stats → db 体积/max_seq/在线数/协议版本/receiver_rev/inbox_unread；Muse 服务启用时另带 muse_authorized/muse_ok/muse_needs_reauth/muse_auto_wake；工作项投影启用时另带 work_ready/open_tickets/attention_tickets
GET  /admin/config → 额外暴露 max_delegation_depth/max_dispatch_failures/max_dag_nodes/max_dag_edges/stream_write_timeout_secs/max_pre_auth_per_ip/max_pre_auth_fails_per_min
GET  /admin/health → { ok, work{ready,last_error}, effects{...}, policy_version, policy_rules,
                       stream{connected_peers,active_streams,fenced_total,write_timeouts_total,pre_auth_rejected_total,draining},
                       orchestration{active_runs,waiting_deps_tickets,circuit_broken_tickets,pending_decision_gates},
                       idempotency{replays_total,conflicts_total,stored_keys},
                       receipts{rejections_total,by_code} }（Phase 3–5 / ADR-0008/0009）
GET  /admin/events/stream → text/event-stream（admin SSE）：`event: admin` 数据 `{event,data,ts}`（message.created/message.acked/message.approved/ticket.updated/resource.*），`event: control` 携带 DRAINING 4503
GET  /admin/tickets?stage=&state=&assignee=&q=&page=&page_size= → 工作项列表（只读投影；stage=attention 表示 person/*）
GET  /admin/attention?page=&page_size= → { ready, counts{stage→n}, items[] }：待审批/待答复/阻塞/执行者离线
POST /admin/tickets/{id}/reassign { assignee, lease_secs? } → { ok, ticket }：结束旧 assignment，开启新 pending；circuit_broken 时 409，改用 /reopen
POST /admin/tickets/{id}/abandon → { ok, ticket }：结束活跃 assignment 并计一次失败
POST /admin/tickets/{id}/reopen { assignee?, lease_secs? } → { ok, ticket }：清零 circuit_broken/consecutive_failures，reopen_count+1，开启新代际
POST /admin/tickets/{id}/deps { depends_on_ticket_id, condition? } → { ok, ticket }：加 DAG 边
POST /admin/tickets/{id}/decision-gate { action: "request"|"approve"|"reject", reason? } | { approve: bool, reason? } → { ok, ticket }：请求/批准/拒绝 Ticket 级 Decision Gate；批准唤醒 assignee，拒绝取消 ticket 并以 decision_rejected 结束 assignment
POST /admin/runs { id?, objective?, coordinator?, max_depth? } → { ok, run }
GET  /admin/runs?status=&participant=&page=&page_size= → { ok, items:[Run] }
GET  /admin/runs/{id} → { ok, run, tickets, deps }
POST /admin/runs/{id}/cancel → { ok, run, tickets, deps }
GET  /admin/prompts/versions → { ok, prompt_version, current{type→revision}, revisions[{revision,agent_type,base_revision,created_at}] }（Phase 4）
GET  /admin/prompts/diff?agent_type=muse&from=&to= → { ok, agent_type, from, to, added[], removed[] }（缺省 to=当前 revision，from=该 revision 的 base_revision；旧数据没有 base 时回退到上一条同类型 revision）
GET  /admin/messages?thread=grp_<slug>&page_size=50[&before_seq=N|&after_seq=N] → 线程分页（默认最新一页，oldest-first；返回 items/total/has_more/oldest_seq/newest_seq，每条带 acked_by 与 room.members）
GET  /admin/update/status → { current{version,tag,protocol,min_client,prompt_version}, mode, job }
POST /admin/update/check  { version }（空=GitHub 最新）→ { version, protocol_change, min_client_change, unknown }
POST /admin/update/apply  { version, acknowledge_protocol_change } → { job_id }；409 update_in_progress
GET  /admin/muse/accounts → { accounts[], facets, status }（Muse 账号授权列表；永不返回 Cookie 值）
POST /admin/muse/accounts { peer_id, label?, cookies, auto_wake?, enabled? } → { account, warning? }
PATCH /admin/muse/accounts/{id} { label?, peer_id?, cookies?, auto_wake?, enabled? } → { account, warning? }
DELETE /admin/muse/accounts/{id} → { ok:true }（立即删除 Cookie 密文）
POST /admin/muse/accounts/{id}/keepalive → { result }（Muse 失败仍 200，看 result.ok）
POST /admin/muse/accounts/{id}/wake → { result }（Muse 失败仍 200；result.ok 只代表 session 有效，result.wake_ok 才是 Noise 验证通过）
POST /admin/muse/keepalive → { summary }；后台正在跑 → 409 muse_busy
GET  /admin/muse/status → { status{running,loop_enabled,last_run,next_run,last_result} }
```

### Muse 直接对话（v2，默认关闭，admin-only）

`GET /admin/muse/accounts` 的响应另带 `chat_status{deploy_enabled,runtime_enabled,active,capacity,jobs,...}`，控制台据此显示“直接对话”开关与入口。所有对话端点都要求 admin 会话；peer token / agent / webhook 无入口。请求体上限 16KB，拒绝未知字段与结构化任务/审批字段。

- `POST /admin/muse/accounts/{id}/chat-access { enabled, reason? }` → `{ ok, account }`。开启是管理员操作开关：账号 `enabled` 且 `auth_state=ok`，部署门必须打开；写 `chat_enabled=1`、复用 `chat_consent_at/by` 作 `enabled_at/by`，同一事务写 `muse.chat.access_grant`（actor `admin`，detail 只含 account/peer/by/reason）。关闭写 `muse.chat.access_revoke` 并停止在途 job 的本地等待。旧路径 `/chat-consent` 已移除（404）。
- `POST /admin/muse/chat { peer_id, text, session_id?, budget_secs?, block_secs?, mode?, client_request_id? }` → **202** + job 快照（即使 block 内已完成/失败仍是 202；HTTP 只表达准入）。
  - 文本：1–4000 Unicode 码点、≤16KB；`session_id` 留空=主聊天，非空必须是已存在的 side chat（`[A-Za-z0-9._:-]{1,128}`）。字面 `main` 是保留字，返回 400 `reserved_session_id`（`muse.chat.rejected` 审计带 `sent=no`），不会创建 job 或静默改投主聊天。
  - `budget_secs` 30–300（默认 180）；`block_secs` 0–20（默认 0；`mode=async` 强制 0，`mode=wait` 仅在 block 内等快照）。
  - `client_request_id` ≤64 字符；同 peer 同 id 10 分钟内返回原 job（`duplicate:true`），同 id 不同文本 409 `idempotency_conflict`。
  - 准入错误：503 `muse_chat_disabled`/`muse_vm_disabled`；409 `muse_chat_access_required`/`muse_account_disabled`/`muse_needs_reauth`/`muse_account_unverified`/`muse_chat_in_progress`（带 `chat_id`）；429 `muse_chat_busy`/`muse_chat_rate_limited`（带 `Retry-After`）；400 文本/字段错误。
- `GET /admin/muse/chat/{id}` → 200 + job 快照（存在即 200，含 failed/timeout；终态保留 1h，进程重启后 404）。快照**不返回操作者文本**；回复只在该 job 的 `reply` 字段。
- `GET /admin/muse/chat/thread?peer_id=...&session=...` → `{ ok, peer_id, session, retention_secs:3600, since, server_time, jobs[], sessions[] }`。jobs 为该成员在选定线程（空=主聊天）最近 1 小时的内存 job，含操作者已发 `text`、`reply`、`status`、`error`、`partial_text`、时间戳与 `budget_secs`；`sessions[]` 是这段时间见过的 side chat id（不含保留字 `main`；真实 side chat 即使已 timeout 仍保留）。**不落库、不读 `chat.history`；重启/超 1 小时返回空 jobs**。仅供 admin，文本不写日志/审计。
- `POST /admin/muse/chat/{id}/cancel {}` → `{ ok, status:"cancelled", cancel:"sent|unsupported|skipped", chat }`；终态 409 `chat_not_active`；不删除已发消息。
- `POST /admin/muse/chat/settings { enabled }` → `{ ok, enabled, status }`；config 部署门关闭时开启 409 `deploy_flag_off`；关闭会停止在途 job（不发 `chat.cancel`）。
- `GET /admin/muse/chat/status` → `{ status{deploy_enabled,runtime_enabled,active,capacity,jobs,default_budget_secs,max_budget_secs,poll_secs,...} }`。
- `POST /admin/muse/chat/probe/approvals { chat_id, probe:true }` → `{ ok, service:1, upstream_status, bytes, body }`。**只读**诊断探针（HTTP 方法为 POST 仅因为带 JSON body；上游是 `GET /approvals`），admin-only，默认关闭（缺 `probe:true` → 403 `muse_probe_disabled`）。复用该 chat job 的既有 Noise 连接/lease 发 service 1 的 `GET /approvals`；上游 2xx 时 HTTP 200，否则 502 且仍返回 `upstream_status`/`body`。不写审计、不写日志。无在途 session → 409 `chat_not_active`；未知 job → 404 `unknown_chat`。
- `POST /admin/muse/chat/{chat_id}/approvals/{approval_id}/decide { decision }` → 审批卡片的唯一决策入口。要区分两个 body：**控制台发给 relay** 的是单字段 `{"decision":"deny|allow_once|allow_always"}`（`approval_id` 在路径；其他字段 → 400 `unknown_field`）；**relay 发给 Muse** 的是服务端拼装的两字段 `{"approval_id":"…","decision":"deny|allow_once|allow_always"}`，控制台不发送 `approval_id` 或 scope。`allow_session`/`allow_today`/`deny_always` → 400 `invalid_decision`。`allow_always` 是目标域持久授权（此站点以后不再弹审批），只有新鲜 `decision_options` 中该 option 的 `label.kind=allow_always_scoped` 且 `label.scope=destination_domain`、并且卡片可决策时才提供/准入；裸字符串、缺 label 或其他 scope 一律 fail closed（不提供按钮，直接提交也会 403 `decision_not_allowed`）。准入要求精确轮次绑定，或通过 **Option C** 的会话级绑定（会话匹配、同会话恰好一条 pending、`requested_at_ms` 不早于本轮、轮次不 ambiguous）；此外 job 必须处于 `waiting`（否则 409 `chat_not_waiting`）、账号 `approval_enabled=1`（否则 403 `muse_approval_access_required`）、审批仍 `pending`。过期返回 409 `approval_expired`；同一审批在确认结束前再次提交返回 409 `approval_conflict`，请求仍在途则返回 409 `already_deciding`。2xx 只表示 `state=submitted`，不是“已生效”。
- `POST /admin/muse/accounts/{id}/approval-access { enabled, reason? }` → `{ ok, account }`。逐成员审批代批开关；与 `chat_enabled` 独立，默认 0。重新授权/peer 变更会重置。
- 终态 `timeout`（以及其他终态）由赢得状态转换的一方写一条 `muse.chat.approval_orphaned`：只对最后一次成功观察为明确 `pending`、未过期、按精确 `round` 或 Option C 的 `session_single_pending` 绑定、本地未提交的卡计入 `candidates`；弱同会话卡（`message_mismatch`/`tool_call_mismatch`/窗外 `session_only`）单列 `same_session_review`，不冒充本轮候选。分类在终态转换时固定；额外审计写库异步执行，不在 job 释放路径上。detail 明确 `warning=last_observed_pending_upstream_unknown`，并带 `scanned`/`cap`/`coverage=complete|capped` 说明 100 张投影上限的覆盖范围；不断言上游仍 pending。`muse_approval_orphan_notify=false` 可只关闭该提醒，`muse.chat.timeout` 审计不受影响。
- `POST /admin/muse/chat/probe/decide`（旧变异探针）**已移除**：路由不再注册，返回 404。所有决策必须走上面的卡片端点；wire-level 决策 helper 为私有函数，不再对外暴露。

job 快照关键字段：`status`（preparing/sending/confirming/waiting/replied/timeout/delivery_unknown/reply_unknown/failed/cancelled）、`approvals[]`（元数据卡片，含 `last_observed_at_ms`/`first_actionable_at_ms`/`submission_dispatched`；后者表示决定帧已写出但结果未确认）、`approvals_observed_at_ms`（0=从未成功读取，>0=最后一次成功读取，空列表与读取失败可区分）、`baseline_seq`、`user_seq`、`sent_at`、`confirmed_at`、`deadline_at`、`reply`、`confidence`、`warnings`、`poll_count`、`last_seq`、`error{code,class,retryable,retry_after_secs}`、`partial_text/draft`、`duplicate`、`visibility`。错误/回复均不回显上游正文或凭证。

### Muse 账号授权与保活（DESIGN §4.9）

- `cookies` 接受浏览器 `Cookie:` 头字符串（`hatch_sess=...; hatch_vml=...`）或 JSON 对象；
  仅 `hatch_sess` 必需（`hatch_vml` 可由 `/api/session` 续签，授权时没有也可），其余（如 `hatch_gw`）
  一并加密保存。响应只返回 `cookie_names` / `essential_ok` / `cookies_exp` / `expires_at`，
  **不返回任何 Cookie 值或密文**。
- 授权/重授权会先调 `GET /api/session` 探测：401 → 400，不落库（重授权时旧 Cookie 保留）；
  新授权遇到 403/429/5xx/超时 → 仍保存但标记 `unverified` 并返回 `warning`，下一轮保活重试；
  重授权遇到这些瞬时失败时保留账号原有的 `auth_state`/`vm_state`/`vm_state_at`，不降级。
- `auth_state`：`ok`（最近一次 session 确认）、`needs_reauth`（401，保留旧 Cookie，后台暂停）、
  `unverified`（尚未确认）。`last_attempt_ok=false` + `last_error` 表示最近一次**已确认的**检查失败；
  瞬时失败保留上次的 `last_attempt_ok` / `last_error` 和原状态。
- `result.ok` = 本次 **session** 有效（session/auth/HTTP 成功），不包含唤醒结果；`result.error`
  也只放 session/auth/HTTP 错误。`result.wake_requested` = wake POST 返回 HTTP 200（请求被接受；
  非 200 不置位）；`result.wake_ok` = 第二次 `/api/session` 为 `assigned` 后，Noise XX 握手成功
  且一次只读 RPC（`chat.unread_count`，404/405 时 `identity`）成功。`vm_state` 只做展示，
  不参与该判定。唤醒失败单独放 `result.wake_error`，`result.wake_state` 为 `unconfirmed`
  （未确认）或 `noise_confirmed`（已确认）；保活/手动唤醒未走到唤醒步骤时仍记为
  `unconfirmed`（保活从选项 B 起每次都记录结果），授权探测未走到唤醒步骤时省略。
  wake HTTP 200 不等于成功：`ok=true` + `wake_ok=false` 表示“会话正常、唤醒未确认”。
- 账号持久化同样分域：`last_error` 只记录 session/auth 错误；`last_wake_error` /
  `last_wake_state` 单独记录最近一次唤醒诊断；保活/手动唤醒在 session 检查阶段失败也会记为
  `unconfirmed` + `wake skipped`，避免旧的唤醒成功看起来仍然有效。唤醒失败不会把账号标成异常。
  升级兼容：旧版本写在 `last_error` 的已知唤醒错误会在读取账号时移入 `last_wake_error`
  （文本不丢弃），并标记 `last_wake_state=unconfirmed`、`last_wake_ok=false`。
- 字段定义：
  - `last_error`：最近一次**已确认的** session/auth 失败原因（`401`、HTTP 200 但
    `status != "assigned"`、Cookie 缺失等）。上次 `auth_state=ok` 时，`403`/`429`/`5xx`/
    超时/非 JSON 等瞬时失败不覆写它，也不把 `last_attempt_ok` 从 `true` 改成 `false`；
    此时保留上次确认的 `auth_state`、`vm_state` 和 `vm_state_at`。`401` 才置
    `auth_state=needs_reauth`。
  - `last_wake_error`：最近一次**唤醒步骤**的诊断，只由 wake/二次 session 复核/Noise
    验证写入，不会写入 `last_error`。wake HTTP 200 仅表示请求被接受，只有复核到
    `status=assigned` 且 Noise 握手 + 只读 RPC 成功才清空它；格式为
    `noise <stage>: <class> (attempt N/3, Xs)`（stage：auth/token/dial/handshake/rpc），
    有界 500 字符，禁止包含 token/cookie/完整 WSS URL/响应正文。
    `last_wake_state=unconfirmed` 表示请求已发出但未确认上线。
  - `last_wake_at` / `last_wake_ok`：最近一次走到唤醒步骤的尝试（**后台保活也计入**，
    因此不会再出现保活唤醒了但时间戳纹不动的陈旧值）。失败会同时写
    `last_wake_state=unconfirmed` + `last_wake_error`，但不会污染 `last_error`。
    离线唤醒的 300 秒冷却只看显式/手动/离线唤醒事件，不读这两个保活记录，避免保活
    刷新后把 `presence.OnOffline` 的恢复唤醒挡在冷却期内。
  - `wake_recovered`：仅当 `wake_ok=true`、`last_wake_error` 为空、
    `wake_state != "unconfirmed"`，且 `peer_last_seen >= last_wake_at` 时为 `true`；
    它表示唤醒后确实收到了心跳，而不只是 Noise 握手成功。
  - `vm_state_at`：最近一次**成功的** `/api/session` 观察到 `vm_state` 的 Unix 秒时间戳。
    只有本次 session 成功（`result.ok=true`）才推进；瞬时失败保留旧值。成功响应缺少
    `vm_state` 时，`vm_state` 归一化为字符串 `UNKNOWN`，但 `vm_state_at` 仍会更新为本次
    确认时间。控制台显示“未知（休眠/未分配）”，tooltip 同时给出原始值、确认时间和
    “仅展示，不参与唤醒判定”。
- `account` 列表行另带 `peer_online` / `peer_last_seen` / `peer_status` / `wake_state` /
  `wake_recovered` / `wake_pending` / `wake_unconfirmed`。`wake_state` 取值：
  `none`（无唤醒记录）、`pending`（旧口径：刚发出、等待心跳窗口）、`unconfirmed`（唤醒未确认，
  即使之后又收到心跳也仍是此值）、`noise_confirmed`（Noise 已验证但尚未收到唤醒后心跳）、
  `running`（旧口径：已确认 RUNNING，仅用于回滚/老数据）、`recovered`（已确认且之后收到过心跳）。
  `noise_confirmed` 不进入 120 秒 `pending` 窗口。
- 列表 `facets`：`ok` = 已启用 + `auth_state=ok` + `last_attempt_ok=true` + `last_error` 为空 +
  非 `wake_unconfirmed`；`wake_unconfirmed` = 前四项成立但唤醒未确认。两者与行 badge
  “正常”/“唤醒未确认”使用同一判定，因此不会同时把同一账号算作正常和异常。`disabled` 单独计数。
- `GET /admin/peers` 的成员行带 `muse` 摘要（仅 admin）；agent-facing `GET /peers` 不返回。
- 错误：`400` Cookie 格式/缺核心/401；`404` 成员或授权不存在；`409` 重复绑定或保活忙；
  `503` Muse 集成未启用（服务端密钥/配置问题）。

### 升级任务视图（DESIGN §10.4）

`job` 为 `null`（从未升级过）或：

```json
{
  "id": "upd-1791…", "version": "v0.15.4",
  "status": "queued|running|ok|rolled_back|failed",
  "detail": "health-failed",
  "started_at": 1791556420, "ended_at": 0, "elapsed_secs": 42,
  "confirmed": false,
  "hint": "已排队 3 分仍未被取件：root timer 可能没有在运行…",
  "log": "10:00:01 STEP queue …\n10:00:14 UPDATE_RESULT ok v0.15.4",
  "phases": [ { "name": "下载并校验 release 文件", "status": "done|active|pending|failed", "detail": "checksum ok" } ]
}
```

- 任务状态存在服务端磁盘（`data_dir/update-jobs/`），所以升级过程中服务重启也不会丢；
  控制台因此可以跨重启持续轮询，`status=ok` 时自动刷新页面。
- `confirmed=true` 表示当前进程运行的就是目标版本（即升级已生效）。
- `hint` 是“卡住了”的可操作提示（排队超 90 秒 / 日志 5 分钟没有增长）。

### 群聊已读明细与解散（DESIGN §9.5）

`GET /admin/messages?thread=grp_<slug>` 默认返回**最新**一页（`page_size` 默认 50、上限 200）；`before_seq` 向更早翻页，`after_seq` 供 3 秒轮询取新消息。响应的 `has_more` 在默认/before 模式下表示还有更早消息，在 after 模式下表示还有更新的消息；`oldest_seq`/`newest_seq` 是本页边界，`total` 是线程总条数。每条消息带服务端计算的 `read` 与 `total`，以及用于
弹层展示具体成员的 `acked_by: [peer_id…]`。`read` 来自 `peer_read_watermarks`，`total` 按消息级
audience 计算（广播、房间成员、私聊收件人；操作者回复走收件箱水位，不计入逐条 ack）：

- **只在入群早于该消息的成员之间统计**：`start_seq < seq`。后来入群的成员既不算已读也不算未读
  （他们看不到那条消息），控制台单独提示"该消息之后入群"的人数。
- **发送者不计**：自己的消息天然已读。所以 `已读 n/m` 的 `m` 是该消息的合格成员数，不是群规模。
- **只统计发给群的消息**：群线程里还夹着发给个人的回复（`to=<peer>` / `to=operator`），它们不是全群
  可见的消息——只有收件人能读、能 ack（`n/m` 分母是 1）；给操作者的回复走收件箱水位而不是逐条 ack，
  所以不显示已读徽标。
- **控制台不得重新推导**：`read/total` 是权威值，`acked_by` 只用于展开已读成员列表。

批量确认（§7.8）：一次唤醒可能带十几条只读消息，`POST /ack` 可以带 `ids` 数组一次确认
（`{"ids":["id1","id2"],"by":"me"}`，≤200 条）。逐条按可见性处理，不可见/未知/待审批的 id
在 `skipped` 里返回而不是让整批失败；重复确认幂等（已 ack 的会再次计为 `acked`，重复拉取不会重投）。

### 群聊回看（发言前对表，§7.8）

`GET /messages/room?room=grp_<slug>&limit=<n>` 给群成员只读回看群里的最新记录（默认 20 条、上限
50，旧到新）。`GET /messages` 是投递队列，会滤掉已 ack 的消息，所以成员 ack 完就再也看不到历史——
两个人认领同一件事，就是缺这个回看接口：

- **只读**：不动游标、不改已读状态，返回结构和 `/messages` 的 items 一致（含 `to`/`thread`/`in_reply_to`）。
- **仅成员**：未知群 `404`、非成员 `403`、标识不带 `grp_` 前缀 `400`。
- **可见性同投递**：返回的消息按投递可见性规则过滤（群消息 = 成员且 `start_seq < seq`），
  加上调用者自己的消息（自己的群消息不回投，但回看时要在时间线上）；群里夹带的私聊回复
  （`to=<peer>`）只有收件人和发送者看得到。
- 系统通知（建群、加人、解散）算时间线的一部分，照常返回。

`POST /admin/rooms/{id}/dissolve` 解散群聊（软删除）：

- 解散前先往群里发一条 `kind=system` 通知（趁别名还能投递），成员因此知道群为什么安静了；
- 之后成员收不到任何消息、`to=grp_<slug>` 一律 400、禁止加人；
- 历史消息保留：控制台在「已解散」分组（默认折叠）里仍可查看；
- 幂等：已解散的群再调一次返回 `{ok:true, already:true}`；未知群 404；审计 `room.dissolved`。

## 资源中心（DESIGN §4.12，ADR 0004/0005/0006）

### Agent：读取与同步

- `GET /resources/current` → `{ok, manifest_rev, resources:[…]}`；只返回授权给调用者的资源。
- `GET /resources/secrets/{name}` → `{ok,name,value}`；未授权与不存在均为 404；`no-store`，写 `secret.fetch` 审计。
- `GET /resources/mcp/{name}` → `{ok,name,config}`；`${secret:NAME}` 已替换；缺授权 409 + `missing_secrets`。
- `GET /resources/skills/{name}` → tar.gz 原始字节；`no-store`。

### Agent：自助上报（ADR 0006）

- `POST /resources/submissions` — JSON：
  - `secret`: `{kind:"secret", name, description, value}`（value 只在此请求体出现）
  - `mcp`: `{kind:"mcp", name, description, content:<中立格式对象>}`
  - `prompt`: `{kind:"prompt", name, description, content:"..."}`
  - 返回 `{ok, submission:{id,kind,name,status:"pending",…}, unchanged:false}`；同名同内容 → `unchanged:true`。
- `POST /resources/submissions/skill` — multipart：`archive`（tar.gz，≤4 MiB）、可选 `description`；名字取自 `SKILL.md`。
- `GET /resources/submissions/mine?status=&page=&page_size=` → 本人提交列表（无正文/无 secret 明文）。
- `DELETE /resources/submissions/{id}` → 撤回本人 pending。
- `POST /resources/takedowns` — `{kind,name,reason}`，仅 live 资源 owner。
- `GET /resources/takedowns/mine` → 本人下架申请。
- 错误：`403` 非 active / 全局或 per-peer 开关关闭；`409` 名称冲突、配额、重复 pending；`429` 每小时提交超限；`413` body 过大。

### Admin：审核（cookie）

- `GET /admin/resource-submissions?status=&kind=&peer=&q=&page=&page_size=` → 列表（secret 永不返回明文；含 pending 计数）。
- `GET /admin/resource-submissions/{id}` → 详情：mcp/prompt 正文；skill 文件清单 + `SKILL.md` 文本；secret 仅元数据。
- `GET /admin/resource-submissions/{id}/archive` → 待审 skill tar.gz；`GET /admin/resources/skill/{name}/archive` → 已发布 skill tar.gz。
- `POST /admin/resource-submissions/{id}/approve` `{name?,description?}`；skill 不接受改名。
- `POST /admin/resource-submissions/{id}/reject` `{note}`。
- `POST /admin/resource-submissions/bulk` `{ids:[],action:"approve"|"reject",note?}`；skill 会返回单项错误，必须逐个审核。
- `GET /admin/resource-takedowns?status=`；`POST /admin/resource-takedowns/{id}/approve|reject`。
- 资源记录多 `owner_peer`（空 = operator）；`PATCH /admin/peers/{id}` 支持 `resource_submit_enabled`；
  `DELETE /admin/peers/{id}?delete_resources=1` 决定是否连同其资源删除。

## MCP 网关（ADR-0007）

进程内 MCP 代理网关（默认关闭；配置见 `CONFIG.md`）。凭据通过资源中心 `secret:<name>` 在服务端内存解析，永不下发或回显明文。

### MCP 协议端点（Streamable HTTP，无状态 JSON-only，`2025-06-18` / `2025-03-26`）

- `GET /mcp/health`（免鉴权）→ `{ ok, enabled, write_enabled }`
- `POST /mcp` → 聚合端点，暴露带前缀工具名（`adsense_*`、`bing_*`、`ga_*`）
- `POST /mcp/{service}` → 单服务端点（`adsense`、`bing-webmaster`、`ga`），暴露短工具名
- 协议与安全约定：
  - `GET`/`DELETE`（除 `/mcp/health`）返回 `405`（带 `Allow` 头）；网关关闭时直接返回 `503 service_disabled`（不读请求体、不写审计）。
  - `Authorization: Bearer <token>` 支持两类身份：`rmk_` 外部 Key 与已授 MCP 权限的 active relay peer token；`min_client` 不满足收 `426`；缺授权/超 scope 收 `403`。
  - 校验 `Origin` 头防 DNS rebinding（跨域 `403`）；Body 上限遵守 `max_body_bytes`（超限 `413`）；JSON 解析错误返回 `-32700`，拒绝批量请求与 `"id": null`（`-32600`）；超限流返回 `429 + Retry-After`。
  - 高风险写（如 `bing-webmaster` `add_blocked_url`）首次调用冻结参数并返回 `{ status:"pending", approval_id, expires_at, params_hash }`；管理员在控制台批准后，发起方在执行窗口（默认 10 分钟）内携带相同参数与 `approval_id` 一次性执行（服务端严格按冻结的 `params_json` 执行，重放返回 `approval_already_used`）。

### Admin 控制台端点（cookie）

- `GET /admin/mcp/health` → 网关开关、`write_enabled`、`has_runtime_overrides`、待审批数（`pending_approvals`）、有效 Key 数及服务概览；`GET /admin/stats` 亦包含 `mcp_enabled`、`mcp_write_enabled`、`mcp_pending_approvals`。
- `PUT /admin/mcp/config` `{ enabled?, write_enabled? }` → 运行时开关 MCP 网关总开关与写总开关，立即生效并持久化到数据库 `settings`（无需重启）；`DELETE /admin/mcp/config` → 清除控制台覆盖，恢复 `config.toml` 默认值。
- `GET /admin/mcp/services`、`GET /admin/mcp/tools` → 已注册服务状态（含 `credential_configured` / `credential_name` / `effective_enabled`、`read_tools`、`write_tools`）、最近调用/错误及工具元数据。
- `PUT /admin/mcp/services/{id}` `{ enabled?, allowed_tools?, write_allowed_tools? }` → 运行时调整单服务开关、读工具白名单（`["*"]` 或显式读工具列表）与写工具白名单（必须显式列名，禁止 `"*"`），立即生效并持久化（无需重启）。服务凭证仍通过资源中心 `PUT /admin/resources/secret/{name}` 配置与轮换，写入后自动失效网关缓存并即时激活服务。
- `GET /admin/mcp/keys`、`POST /admin/mcp/keys`（默认仅读 scope；`plaintext` 仅返回这一次）、`POST /admin/mcp/keys/{id}/rotate`、`POST /admin/mcp/keys/{id}/revoke`。
- `GET /admin/mcp/peers`、`PUT /admin/mcp/peers/{peer_id}` `{ scopes, enabled?, note? }`、`DELETE /admin/mcp/peers/{peer_id}`。
- `GET /admin/mcp/approvals?status=&principal=&service_id=&tool=&page=&page_size=`、`GET /admin/mcp/approvals/{id}`、`POST /admin/mcp/approvals/{id}/approve`、`POST /admin/mcp/approvals/{id}/reject`。
- `GET /admin/mcp/audit?actor=&service_id=&tool=&outcome=&approval_id=&since=&until=&page=&page_size=`、`GET /admin/mcp/audit/export`（CSV 导出，上限 10000 行，已做公式注入转义）。
- `POST /admin/mcp/dry-run` `{ service, tool, params }` → 校验参数并计算 `params_hash`，不写状态、不调上游。


## 结构化拒绝回执与 Idempotency（Phase 4–5）

### 回执信封

除 `ok`/`error` 外，所有 4xx/409 增加稳定字段：

```json
{
  "ok": false,
  "error": "assignment_fenced: ...",
  "code": "assignment_fenced",
  "effects_applied": false,
  "retryable": false,
  "next_steps": ["stop_writing", "escalate_to_human"],
  "next_action": "escalate",
  "data": {"ticket_id": 42, "current_assignee": "dave", "generation": 7}
}
```

- `duplicate_id`、`permission_already_decided`、`status_already_terminal` 的
  `effects_applied=true`（副作用已发生）；其余拒绝为 `false`。
- `decision_gate_pending` 表示 ticket 正在等待人工决策；worker 的
  `status != cancelled` / `result` 会被 409 拒绝，`status=cancelled` 和
  `permission_decision` 仍允许。
- `next_action` 取值：`retry|wait|reassign|re_onboard|escalate|stop`。

### `Idempotency-Key`

可选的 `Idempotency-Key` 请求头（≤128 字符）适用于：

- `POST /messages`、`POST /runs`、`POST /runs/{id}/cancel`、`POST /admin/runs`、
  `POST /admin/runs/{id}/cancel`
- `POST /tickets/{id}/{claim,renew,abandon,deps,decision-gate}`
- `POST /admin/tickets/{id}/{reassign,abandon,reopen,deps,decision-gate}`

作用域为认证 actor（peer.ID 或 `admin`）+ key + body hash。命中同 key/body 时
返回原 2xx 响应并带 `X-Idempotency-Replay: 1`；同 key 不同 body 返回
`409 idempotency_conflict`。只有 2xx 被缓存，4xx/5xx 永远不会被重放。
无该请求头时行为与旧版本完全一致。
