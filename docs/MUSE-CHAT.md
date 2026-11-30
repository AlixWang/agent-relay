# Muse 直接对话（v2）

后台以成员已授权的 muse.ai 登录态，通过原生 Noise 网关的 `chat.stream` / `chat.history` 发纯文本并读回复。默认关闭，admin-only，逐成员由管理员一键开通；消息进入成员自己的 Muse 主聊天（或指定且已存在的 side chat），成员可见。**不是**任务下发、不是回执、不是审批通道。

v2 相对 v1 的变化：删除开通同意弹窗与两次发送确认，`chat_enabled` 从“成员同意记录”改为“管理员操作开关”；对话从 modal 抽屉改为独立页面 `#muse-chat`，线程来自内存 job（1 小时）；R3 审批卡片已实现，但逐成员 `approval_enabled` 默认关闭；隐藏探针保留用于 P0–P2 证据。

## 三层开关

1. **部署门** `muse_direct_chat_enabled`（默认 `false`，改动需重启）。
2. **运行时 kill switch**：`POST /admin/muse/chat/settings {enabled}`，即时生效；关闭时停止在途 job 的本地轮询并关连接，但**不**逐条发送 `chat.cancel`，避免关闭动作放大成上游 RPC 洪峰。
3. **成员开关** `muse_accounts.chat_enabled` 默认 0，语义是管理员操作开关，不再是成员同意记录。成员行“对话”按钮：未开通时点一次即开通并进入；已开通直接进入。开通只写一条 `muse.chat.access_grant` 审计，不审计每次打开页面。

没有“全部开启”按钮；没有成员自助端点；agent / peer token / webhook / cron 都不能调用。所有 admin 等效，审计 actor 固定 `"admin"`，不伪造人级归因。

### 复用列与旧数据

- `chat_consent_at/by` 复用为 `enabled_at/by`，**零 DDL**；`chat_consent_version/evidence` 停止读写，列保留作废弃（不删除）。
- 旧 opt-in 行 grandfather：升级后仍为开通，语义自动变成管理员开关，不批量重置。
- 旧审计行保留。v1 时期的 `muse.chat.opt_in/opt_out` 含义是“成员同意”，v2 之后不再写入；新行一律用 `access_*`。

### 重置规则

换 cookie（重新授权）或换 `peer_id` 时 `chat_enabled` 仍重置为 0（安全不变量不变：开通跟的是已核验身份绑定），并写 `muse.chat.access_reset`（actor `system`，reason=`reauthorized` / `peer_changed`）。重新开通只需在成员行再点一次“对话”。

## 对话页

- 子路由 `#muse-chat?peer=<peer_id>&session=<session_id>`，属于 Muse 信息架构，无侧栏项；唯一入口是 Muse 成员行的“对话”按钮。不复用 `#page-threads`。
- 桌面双栏：左侧已开通成员，右侧线程 + 常驻输入框；移动端左栏变抽屉（`.cmd-layout.sessions-open`）。复用 `.cmd-*` 视觉，但是独立页面。
- 线程来源只有本进程内存 job：`GET /admin/muse/chat/thread?peer_id=...&session=...` 返回最近 1 小时的 jobs（操作者已发文本、回复、状态）。刷新后同进程 1 小时内可恢复；进程重启或超过 1 小时显示边界提示 + “去 Muse 查看”。**不落库、不读 `chat.history` 回填**。
- 历史文本只在 thread 端点返回（admin-only、不写日志/审计）；job 轮询端点 `GET /admin/muse/chat/{id}` 仍不返回文本。
- 一次一个在途 job：发送按钮在 active 时禁用（仍可继续打字）。收到 409 `muse_chat_in_progress` 时自动附着现有 `chat_id` 读取进展；不排队。
- 可通过页眉下拉切换线程，也可在「对话设置」输入已有线程 ID。`session` 参数标识线程，未知 ID 由服务端返回 `unknown_session`。空 `session` 表示成员主聊天；字面 `main` 是保留字，`StartChat`/`ChatThread` 统一返回 400 `reserved_session_id`，不会创建 job，也不会静默改投主聊天。旧链接带 `session=main` 时，控制台**先显示保留字错误，再 `replaceState` 移除 `session=main`，最后以空 session 读取主线程**；手填 `main` 的错误显示在「对话设置」对话框内的错误元素中，不会落到对话框背后的对话页。
- 「对话设置」可调整等待回复的时长：面板默认选中服务端上限（`max_budget_secs`，示例配置 300 秒；服务端 `muse_chat_default_budget_secs` 仍默认 180 秒），范围 30–300 秒。Muse agent 长任务常超过 3 分钟，且 `timeout` 是终态（不追认迟到回复），所以默认给足上限。倒计时从确认投递开始。
- 对话进行中，输入区显示「停止」。确认后调用 `chat.cancel`。「对话设置」内可查看运行时状态、返回 Muse 页或停用成员。停用仍需确认，记录 `access_revoke` 审计并停止本地等待。
- 输入框上方常驻提示，说明成员可见、消息不可撤回、可能触发 agent 操作，以及原生审批入口。
- 异常按状态/错误码呈现，**绝不自动重发、绝不伪造成功**。`delivery_unknown` 只能新发一条（新 `client_request_id`）并重新确认；`timeout` 不自动 cancel；`ambiguous` 照旧标注。
- 任务隔离：独立路由/视觉/输入；没有 task/result、task/chat kind、@、ack。

## 端点

见 `docs/API.md` 的“Muse 直接对话”一节。POST 成功固定 202；job 的 `status/error` 才表达运行结果。`GET` 对存在的 job 一律 200，终态保留 1 小时（内存，不落库，重启即 404）。审计不受 job GC 影响。

## 状态机

```
preparing → sending → confirming → waiting → replied
                                             ├ timeout
                                             ├ delivery_unknown
                                             ├ reply_unknown
                                             ├ failed
                                             └ cancelled
```

- `preparing`：worker 在 `opMu` 内做 session/token/必要时 wake；失败未发消息。
- `sending`：读 baseline（`chat.history`）+ 最近 5 条 busy check，然后 `muse.chat.sending` 审计；审计写不进去就不发。之后写 `chat.stream`。
- `confirming`：写前失败或 `chat.stream` 明确拒绝（401/403/404/429）直接报错。请求可能已写入时，即使流 reset、断连或 echo 超时（≤10s），也只读 history 确认（≤5s）。仅匹配到 baseline 之后自己的 `message.user` 才算已投递；未匹配或无法读取 → `delivery_unknown`，**绝不自动重发**。
- `waiting`：从确认投递起算预算（默认 180s，最大 300s），每 2s ±10% 轮询 `chat.history limit=20`；连续 3 次瞬态失败才重连一次只读继续，再失败 → `reply_unknown`。
- 回复判定：`message.assistant` + `seq>baseline` + 两处 `reply_to_message_id` 都为空 + 有文本/agent 附件/卡片 + `status` 非空 + scope 匹配；`reply_to_message_id` 非空是主动推送，不算回复。同一窗口的后续候选放 `additional_replies`；期间有其他 user → `confidence=ambiguous` + warning，不阻断返回。
- 超时**不**自动 cancel；显式 `cancel` 才 best-effort 发 `chat.cancel`（4s 超时，4xx 视为 unsupported），无论 RPC 成败本地都 `cancelled`。不调用 `delete_turn`，不删除已发消息。
- 终态转换的赢家会检查最后一次成功观察到的审批卡：仅当卡片明确 `status=pending` 且 `state=pending`、未过期、按**精确 round** 或 **Option C 的 `session_single_pending`** 绑定、且本地未提交时，才计入 `candidates` 并额外写一条 `muse.chat.approval_orphaned`。`association=session` 但 `message_mismatch`/`tool_call_mismatch`/未满足本轮时间窗的 `session_only` 属于“同会话待核对”，单列 `same_session_review`，不冒充本轮候选；只有 review 卡时仍会写该审计（`candidates=0`）供人工核对；`unassociated` 不计入。文案只声称“最后一次观察为 pending，当前上游状态未知”，不断言仍在 Muse 待处理。
- 分类在赢得终态转换时固定（`finish` 内、同一把 job 锁下），额外的孤儿审计写库异步执行，**不在 `releaseChat`/`job.done` 路径上**：SQLite 忙或写失败只记日志/计数，不会让成员等下一次聊天，也不会因为等库期间审批过期而漏报。可用 `muse_approval_orphan_notify=false` 单独关闭该提醒，`muse.chat.timeout` 审计不受影响。
- 告警只扫描控制台审批投影（上限 100 张）：detail 记录 `scanned`/`cap`/`coverage=complete|capped`。`coverage=capped` 表示已达到投影上限，按 `approval_id` 排序靠后的卡可能未被扫描，需要到成员 Muse 复核完整列表。
- 媒体：只返回回复事件自带附件元数据；不等待/不下载后到的 media，不追 presentation。

## 并发、lease 与限流

- 每成员 1 个活跃对话；第二个请求 409 `muse_chat_in_progress` 并带原 `chat_id`。
- 全局 4 条活跃连接；超出 429 `muse_chat_busy` + `Retry-After:5`，不排队。
- 每成员 6 条/分、30 条/时；全局 30 条/分；超出 429 `muse_chat_rate_limited`。
- job map 上限 256；终态 1h GC，活跃 job 不淘汰。
- 对话持有账号 lease；`Keepalive`/`Wake`/`KeepaliveAll`/`MaybeWakeOffline` 在 lease 存在时让路（409/跳过），避免同一账号的 Noise 连接互相抢读。对话准备阶段仍复用 `opMu` 保护 cookie/账号行，但 stream/轮询全程不持 `opMu`。

## 审计

只写 `audit_log` 元数据，不写全文/回复全文/审批标题/详情/凭证：

| action | actor | 关键字段 |
|---|---|---|
| `muse.chat.access_grant` | `admin` | account, peer, by, reason, source=console |
| `muse.chat.access_revoke` | `admin` | account, peer, by, reason, source=console |
| `muse.chat.access_reset` | `system` | account, peer, reason=reauthorized/peer_changed |
| `muse.chat.approval_access_grant` | `admin` | account, peer, by, reason, source=console |
| `muse.chat.approval_access_revoke` | `admin` | account, peer, by, reason, source=console |
| `muse.chat.approval_access_reset` | `system` | account, peer, reason=reauthorized/peer_changed |
| `muse.chat.approval_deciding` | `admin` | chat, peer, approval_id, decision, binding=round/session |
| `muse.chat.approval_decided` | `system` | chat, approval_id, decision, binding=round/session, result=2xx/4xx/5xx/transport, upstream_status |
| `muse.chat.runtime_flag` | `admin` | enabled, by |
| `muse.chat.disabled` | `admin` | active_jobs, reason=kill_switch |
| `muse.chat.sending` | `admin` | chat, peer, account, session, baseline, text_len, text_sha256, request_id, access=1 |
| `muse.chat.sent` | `system` | chat, echo, user_seq, delivery=confirmed, elapsed_ms |
| `muse.chat.replied` | `system` | chat, reply_seq, reply_id, reply_status, elapsed_ms, polls, confidence |
| `muse.chat.timeout` | `system` | chat, partial, last_seq, elapsed_ms, polls, history_reads, history_errors, new_event_polls, last_seq_advanced, assistant_events, draft_events |
| `muse.chat.cancelled` | `system` | chat, cancel=sent/unsupported/skipped |
| `muse.chat.failed` | `system` | chat, stage, error_class |
| `muse.chat.delivery_unknown` | `system` | chat, reason, last_seq |

`sending` 审计失败会阻断发送；终态审计失败只记服务端日志（消息可能已发出，不能回滚）。保留期沿用 `audit_retention_days`（默认 30 天）。旧 `muse.chat.opt_in/opt_out` 行保留但不改写。

## 审批卡片（R3，默认关）

- 独立开关 `muse_accounts.approval_enabled`，默认 0；与 `chat_enabled` 无关。admin-only 端点 `POST /admin/muse/accounts/{id}/approval-access {enabled, reason}`；重新授权/peer 变更会重置为 0。
- 只在 job `waiting` 窗口内轮询 sentinel `GET /approvals`：独立 10s 间隔、单次 9s 超时、单飞、失败退避、job 终态即停；原始 body 不落库/不写日志。
- 关联（D4）：先按账号（审批经该 job 的自己账号连接取得），再要求 `session_scope_id`/`thread_id` 匹配 resolved sid；scope 带 `message_id`/`tool_call_id` 时必须匹配本轮历史 id，否则不能按 tool-call 级绑定。**Option C（会话级兜底，2026-11-29）**：仅当会话匹配、但 message/tool 未匹配时，若 ① 同会话（含无 session id 的不可排除项）恰好只有 1 条 pending，② `requested_at_ms` 存在且不早于本轮 `SentAt`，③ 轮次不 ambiguous，才把卡片标为 `association=session`、`association_reason=session_single_pending` 并在 UI 明示“会话级绑定 · 非工具级”后允许决策；任一条件缺失即只读。精确 message+tool 匹配仍为 `round`，不受上述计数/时间门影响；没有 `submission_message_id` 兜底，也不放宽 tool 检查。
- 逐条决策端点 `POST /admin/muse/chat/{chat_id}/approvals/{approval_id}/decide`，控制台发给 relay 的 body 只有单字段 `decision=deny|allow_once|allow_always`（其他字段 400 `unknown_field`；`allow_session`/`allow_today`/`deny_always` 仍 400 `invalid_decision`）。relay 发给 Muse 的内部 body 是两字段 `{"approval_id":"…","decision":"…"}`；控制台不发送 `approval_id` 或 scope。`allow_once` 不再要求 `turn_grant_eligible`（该字段是上游关于轮次级放行的提示，不是 `decision_options` 的可用性开关；2026-11-29 的审批 35127739 在 `turn_grant_eligible=false` 时原生卡片仍提供 Allow once）；`allow_always` 是用户 2026-11-29 10:54 明确拍板的持久站点授权，只有新鲜 `decision_options` 中该 option 的 `label.kind=allow_always_scoped` 且 `label.scope=destination_domain`、并且卡片可决策时才提供/准入；裸字符串、缺 label 或其他 scope 一律 fail closed。准入要求精确轮次绑定或通过 Option C 的会话级绑定（见上一条），只有 job `waiting` 才准入（否则 409 `chat_not_waiting`），并钉住校验过的 session/sid 贯穿列表拉取与决策；服务端重新拉列表校验状态/关联/eligibility；`approval_enabled=0` 403；过期 409 `approval_expired`；同一审批在确认结束前再次提交 409 `approval_conflict`，请求仍在途 409 `already_deciding`。最终开关复查 + 决策审计 + 上游调用与撤销/重新授权/peer 换绑串行化。
- 审计顺序：决策前 `muse.chat.approval_deciding`（写失败阻断发送），决策后 `muse.chat.approval_decided`；只存元数据（approval_id/chat_id/peer/decision/binding/result）。`allow_always` 现在按用户明确授权提供并准入（旧 D8 禁令已于 2026-11-29 被推翻），仅在上游列出且该 option 的 label 验证为 `allow_always_scoped`/`destination_domain` 时出现。
- 卡片只投影严格 allowlist 的 scope 键；不再透传上游 `display`/`display_name` 自由文本。审批自身 `request_expires_at_ms` 过期时卡片为只读 `expired` 状态。
- 2xx 只算 `submitted`；确认器在 30s 内复查状态与 history，才进入 `confirmed`/`unconfirmed`。卡片同屏显示“中继可处理至”（job 预算截止）和“Muse 审批到期”（上游绝对到期）两个互不相同的时钟；首次可决策提示一次，临近 Muse 到期再提醒一次。job 终态卡片冻结，文案为“中继已停止等待。上次查看时此审批待处理，请到成员 Muse 核对；不要连续重发”，不再断言审批仍在 Muse 待处理。

## 审批探针（隐藏）

只读探针保留用于设计报告 §4.5 的 P0–P1 证据；P2（逐条决策）的变异探针路由已在 2026-11-28 修复中移除，所有决策只走审批卡片端点（见上）。探针是 admin-only、默认关闭、明确标注的实验入口：

- 复用某个在途 chat job 的既有 Noise 连接与 lease，不新建连接；service 1 = sentinel。
- 请求必须带 `"probe": true`，否则 403 `muse_probe_disabled`。
- 输出只回到请求方（探针环境），不写审计、不写服务端日志；不要把返回正文贴进报告或工单。
- 只读：探针只发 `GET /approvals`，不提交任何决策；`POST /admin/muse/chat/probe/decide` 已移除（404）。
- 每个请求只做一步，不批量、不自动、不重试。

### P0：service 1 可达

先开一个对话 job（保持 `waiting`，预算留足），然后：

```bash
curl -sS -b "<admin cookie>" -H 'content-type: application/json' \
  -d '{"chat_id":"mc_...","probe":true}' \
  https://<relay>/admin/muse/chat/probe/approvals
```

`upstream_status` 为 2xx 即 P0 通过；失败返回 502 并带 `upstream_status` 与原响应正文。不要求有待批项。

### P1：待批项全字段

同一端点返回 `body`（`/approvals` 原始 JSON，约 123KB）。在探针环境内检查每条 pending 项的 `decision_options` 与 `scope` 字段。**只记录字段名与形状，不把标题/详情写进报告。**

### P2：逐条决策（旧探针路由已移除）

`POST /admin/muse/chat/probe/decide` 不再注册，返回 404。它曾经绕过 `approval_enabled`、本轮关联、`approval_deciding` 审计与单飞锁，因此不能作为决策入口保留。

需要演练决策时，只能在操作员在场、staging 环境、审批卡片真实出现后使用受保护的卡片端点：

```bash
curl -sS -b "<admin cookie>" -H 'content-type: application/json' \
  -d '{"decision":"deny"}' \
  https://<relay>/admin/muse/chat/mc_.../approvals/ap_.../decide
```

- 端点要求 job `waiting`、该成员 `approval_enabled=1`、审批仍 `pending` 且关联本轮（或通过上述会话级 Option C 门控）；2xx 只表示“已提交”，随后由确认器在 30 秒窗口内观察状态与 agent 是否继续。
- 不做真实生产决策（`allow_once`/`allow_always`/`deny` 均只在单测/假上游验证）；任何失败都按运行手册关闭开关并停止。

## v2 落点（R1–R26）

| # | 实现 |
|---|---|
| R1–R3 | `chat_enabled` 管理员开关，默认 0；仅 admin；持久到停用/reauth/peer 变更 |
| R4–R5 | 换 cookie / 换 peer 重置 + `access_reset`（system） |
| R6–R7 | 删除 peer_id 输入确认与每次发送确认；保留可见性提示 + 首条内联提示 |
| R8 | 部署门/运行时开关不变 |
| R9–R10 | 列复用、零 DDL；旧 opt-in grandfather；version/evidence 停读写 |
| R11–R12 | actor 固定 `"admin"`；新增 access_reset |
| R13–R15 | `#muse-chat` 子路由；仅成员行入口；桌面双栏/移动单栏 |
| R16–R17 | thread 端点只读内存 1h；job GET 仍无文本 |
| R18 | 单在途；409 附着；不排队 |
| R19 | session 属线程身份，切换不新建 sid |
| R20 | 预算默认 180，30–300，确认投递后倒计时 |
| R21 | 停止确认 + cancel；关闭回列表；停用 danger + revoke |
| R22 | 聊天页只读徽标 + 回 Muse 链接 |
| R23 | 状态/错误码表；不自动重发、不伪造成功 |
| R24 | 无 task/result、kind、@、ack |
| R25 | 先探针；R27–R33 已实现，真实 allow_once/allow_always/deny 仍待 staging（D10） |
| R26 | `sendServiceFrameService` 显式 service；读循环不变；复用 job 连接 |

## 已知限制

- job 和回复文本只在内存；进程重启后 404，页面只显示边界提示。全文以成员 Muse 会话为准。
- 不读 `chat.history` 回填，所以刷新后只能看到本进程 1 小时内的操作者已发消息；成员在 Muse 里发的其他消息不会出现在后台。
- `chat.cancel` 是 best-effort；未验证的 `delete_turn` 绝不调用，所以后台不能撤回已发消息。
- 超时后 Muse 侧生成可能继续；控制台只显示“已停止等待”。
- side chat 必须已存在；v2 不创建/不重命名会话。
- 回复归属在主聊天有人同时说话时只能标 `ambiguous`，无法做因果证明。
- 审计 actor 只能是 `"admin"`，无法区分具体管理员；本改版不伪造人级归因。
- 审批卡片 UI、轮询、关联、决策审计已实现；`approval_enabled` 默认 0。真实 allow_once/allow_always/deny 尚未在 staging/生产演练（D10），轮次级 `tool_call_id` 的实测匹配与 allow_always 的上游生效形状仍需验证。
- 旧 v1 审计行（`opt_in/opt_out`）的语义是成员同意，不能与 v2 的 `access_*` 混读；以发布时间区分。
