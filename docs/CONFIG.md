# CONFIG.md — agent-relay 配置参考

配置文件为 TOML（默认 `/etc/agent-relay/config.toml`），完整示例见
`configs/config.toml.example`。未知字段会启动失败（拼写 fail-fast）。

## 字段表

| 键 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `listen_addr` | string | `"auto"` | `"auto"`/`"tailnet"` = 绑定 `tailscale ip -4`，失败回退 `127.0.0.1`；其他值原样使用（`127.0.0.1` 用于测试，公网模式才可用 `0.0.0.0`） |
| `port` | int | `18789` | 监听端口 |
| `data_dir` | string | `/var/lib/agent-relay` | SQLite 文件 + `archive/` JSONL 归档目录 + `muse-cookie.key`（Muse Cookie 加密密钥）+ `secrets.key`（资源中心密钥加密密钥；丢失后已登记密钥不可恢复） |
| `public` | bool | `false` | 公网 HTTPS 模式；`true` 时必须配 `tls_cert`+`tls_key`，UI cookie 才带 `Secure` |
| `tls_cert` / `tls_key` | string | `""` | 公网模式证书路径（Let's Encrypt 或自备） |
| `admin_password_hash` | string | `""` | bcrypt hash；`agent-relay -hash 'pw'` 生成。为空则启动时打印一次性随机密码（重启失效，仅开发用） |
| `protocol` / `min_client` | int | `1` / `1` | 协议版本与最低兼容；低于 `min_client` 的 peer 收 `426` |
| `online_timeout_secs` | int | `300` | presence 在线窗口（DESIGN §4.5） |
| `verify_timeout_secs` | int | `600` | 冒烟验证超时；超时标 `failed` 并区分 `registered_never_polled` / `polled_never_acked` |
| `fuse_max_messages` | int | `500` | 普通 1:1 线程最大消息数，超限 `409 loop_fuse_tripped`（UI 可 reset，不删历史）。群聊与 operator 私聊不走这条 |
| `fuse_max_age_secs` | int | `86400` | 普通 1:1 线程最大存活 24h。群聊与 operator 私聊豁免，改走下面的滚动窗口 |
| `rate_per_minute` | int | `60` | 每身份每 60s 上限（前 10 条 burst 放行），超限 `429` + `Retry-After` |
| `allow_peer_tasks` | bool | `true` | 是否允许 peer 给其他 peer 发 `kind=task`；`false` 时 peer→peer 返回 `409 task_not_allowed`（peer→operator/system 与 operator/system 发起均不受限，Phase 3） |
| `require_task_approval_from_peers` | bool | `false` | `true` 时 peer→peer 的 task 自动 hold，等控制台审批后投递（Phase 3） |
| `max_open_permissions` | int | `10` | 单 thread 未过期 open 权限请求上限，超限 `409 permission_rate_limited`（0=不限） |
| `progress_throttle_secs` | int | `10` | `status/progress` 每发送方每 thread 最小间隔，超限 `409 progress_throttled`（0=不限） |
| `permission_ttl_secs` | int | `600` | `permission_request` 缺省过期秒数（单请求 `expires_in_secs` 60–3600，可夹逼，上限硬顶 3600） |
| `message_ttl_days` | int | `30` | 线程最近一条消息超过该天数后，全 ack 且超期的消息归档为 `archive/YYYY-MM.jsonl` 后删除；活跃线程整体保留 |
| `peer_prune_after_days` | int | `7` | 超期未见的 peer 行删除（token 保留，可随时回来） |
| `audit_retention_days` | int | `30` | 审计日志保留天数（0=不按天清理） |
| `agent_log_retention_days` | int | `7` | Agent 运行日志保留天数（`POST /logs`，独立于审计日志；0=不按天清理） |
| `agent_log_rate_per_minute` | int | `60` | 单 peer 每分钟最多上报多少条 Agent 日志事件（超出 `429 + Retry-After`） |
| `agent_log_max_rows_per_peer` | int | `20000` | 单 peer 保留的 Agent 日志最大行数，超出按最旧删除（0=不限） |
| `offline_webhook_url` | string | `""` | peer 由在线转离线时 POST `{"kind","key","peer_id","offline_secs","ts"}`，并带 `X-Agent-Relay-Effect-Kind/Key` 头；由持久化 effects 队列重试，接收方按 kind+key 幂等（Phase 3） |

| `max_body_bytes` | int | `1048576` | 请求体上限 1 MiB |
| `resource_self_registration` | bool | `true` | 是否允许 active 助手向资源中心提交资源（全局开关；关闭后现有资源与授权不受影响） |
| `resource_pending_max_per_peer` | int | `20` | 单个 peer 的 pending 提交上限 |
| `resource_live_max_per_peer` | int | `100` | 单个 peer 拥有的 live 资源上限 |
| `resource_submit_per_hour` | int | `10` | 单个 peer 每小时最多提交次数 |
| `resource_pending_ttl_days` | int | `30` | pending 提交未处理自动过期天数（0=不过期；过期清除正文） |
| `resource_notify_batch_secs` | int | `600` | 同一 peer 的待审核通知合并窗口秒数（0=不合并） |
| `scripts_update_enabled` | bool | `true` | watch 脚本自更新下发总开关：peer 上报的 `script_version` 与服务端内嵌脚本不同时，heartbeat 带 `script_update`（§8.9b）。关闭后不再下发，但上报、存储和控制台展示照常——用作 kill-switch |
| `stream_keepalive_secs` | int | `20` | SSE 保活间隔秒（0=用 20；上限 120，§4.4b） |
| `stream_max_per_peer` | int | `3` | 单身份并发流上限，超限 `429`（0=用 3，§4.4b） |
| `stream_write_timeout_secs` | int | `10` | SSE 单帧写超时秒（0=关闭；上限 120）。超时计入 `/admin/health` 的 `stream.write_timeouts_total` 并断开连接，不删消息（ADR-0008） |
| `max_pre_auth_per_ip` | int | `16` | 每源 IP 同时进行中的预认证请求上限（`/register`、`/admin/login`、Bearer 鉴权）；超限 `429` + `Retry-After: 5`，0=关闭（ADR-0008） |
| `max_pre_auth_fails_per_min` | int | `30` | 每源 IP 滚动 60s 内允许的认证失败次数；只统计无效 token/错误密码/失败注册，合法请求不计数；超限 `429`，0=关闭（ADR-0008） |
| `max_delegation_depth` | int | `4` | 嵌套委托深度上限（1-32）；与 `runs.max_depth` 取较小正值，超限 `409 delegation_depth_exceeded`（ADR-0009 Phase 3） |
| `max_dispatch_failures` | int | `3` | 连续派工失败熔断阈值（1-20）；达到后 `circuit_broken=1`、`person/circuit_broken`，需人工 `/admin/tickets/{id}/reopen`（Phase 3） |
| `max_dag_nodes` | int | `100` | 单个 Run 的 Ticket 节点上限（1-1000），超限 `409 dag_limit_exceeded`（Phase 2） |
| `max_dag_edges` | int | `200` | 单个 Run 的 DAG 边上限（1-5000），超限 `409 dag_limit_exceeded`（Phase 2） |
| `profile_refresh_days` | int | `7` | 简介超期天数：heartbeat 带 `profile_refresh=true` 提醒更新（0=不提醒，§8.7） |
| `max_room_members` | int | `16` | 单个群聊的成员上限（2-64，§6.8） |
| `room_fuse_max_messages` | int | `60` | 群聊和 operator 私聊（`op/<peer>`）在窗口内最多消息数，超限 `409 loop_fuse_tripped`；窗口过去即可再发，不会被整线程熔断锁死 |
| `room_fuse_window_secs` | int | `3600` | 上面这条窗口的秒数（≥60，§6.8），群聊与 operator 私聊共用 |
| `muse_keepalive_secs` | int | `900` | Muse 后台保活周期；0=关闭后台循环（手动按钮仍可用），>0 必须 ≥60（§4.9） |
| `muse_wake_cooldown_secs` | int | `300` | 同一账号两次自动唤醒的最小间隔；0=使用默认 300，>0 必须 ≥60 |
| `muse_http_timeout_secs` | int | `12` | 调 muse.ai 的单请求超时（1–60） |
| `muse_auto_wake` | bool | `true` | 全局自动唤醒开关；账号级 `auto_wake` 还可单独关闭 |
| `muse_base_url` | string | `"https://muse.ai"` | Muse 控制面地址；生产必须 https，http 仅允许 loopback（测试） |
| `muse_proxy_url` | string | `""` | 出站代理（http/https/socks5）；空=使用服务环境里的 `HTTPS_PROXY` |
| `muse_direct_chat_enabled` | bool | `false` | 直接对话部署门（D22 第一层）。关闭时所有对话准入 503。改后需重启 |
| `muse_chat_max_concurrent` | int | `4` | 全局活跃对话硬顶，1–4；不排队，超出 429 + `Retry-After:5` |
| `muse_chat_default_budget_secs` | int | `180` | 默认等回复预算（30–300），从投递确认起算 |
| `muse_chat_max_budget_secs` | int | `300` | 单次对话可请求的最大预算（30–300，且 ≥ 默认值） |
| `muse_chat_poll_secs` | int | `2` | history 轮询间隔（1–2；抖动 ±10%） |
| `muse_chat_per_peer_per_minute` | int | `6` | 每成员每分钟发送上限（1–6） |
| `muse_chat_per_peer_per_hour` | int | `30` | 每成员每小时发送上限（1–30） |
| `muse_chat_global_per_minute` | int | `30` | 全局每分钟发送上限（1–30） |
| `muse_approval_orphan_notify` | bool | `true` | 终态且最后一次观察到 pending 审批时，额外写一条 `muse.chat.approval_orphaned` 提醒；`false` 只关闭该提醒，`muse.chat.timeout` 审计始终保留 |

> v1.10.1 日志降噪：审计默认保留 30 天、Agent 日志默认保留 7 天。生产 `config.toml` 若显式设置过这两个键，默认值不会生效，升级时需同步改配置。升级后的首次 retention 会一次性清理历史 `muse.auto_wake` 成功行与全部 `peer.offline` 行（写一条 `retention.purged` 审计记录删行数），失败/带错误的 auto_wake 行保留；该清理由 settings 标记守卫，之后不再扫描全表。

## Muse 保活（可选）

控制台的「Muse 保活」页为每个 muse 成员绑定一个 muse.ai 账号（粘贴
`hatch_sess` 登录态即可，`hatch_vml` 可选）。服务端调用的控制面端点：

- `GET /api/session`：续签 `hatch_vml` / `hatch_sess`，返回当前 `vm_id` /
  `vm_state` / `endpoint_url`；
- `POST /api/hatch/vm/wake`：唤醒沙盒 VM；HTTP 200 只算“请求已接受”；
- `POST /api/auth/check` → `POST /api/hatch/token`：唤醒后取一次性 hatch token；
- `wss://hatch.metaaivm.com/v1/noise`：完成 Noise XX 握手并调用一次只读 RPC
  （`chat.unread_count`，404/405 时 `identity`）。`vm_state` 只做展示，不参与
  唤醒成功判定；最多 3 次拨号、25 秒总预算。

行为约定：

- **401** = Cookie 失效 → 标记 `needs_reauth`，保留旧 Cookie，后台暂停该账号直到重新授权；
- **403/429/5xx/超时/非 JSON** = 瞬时失败 → 保留 Cookie 与上次有效状态，下一轮重试；
- 每次唤醒前都重新取当前 `vm_id`，不使用缓存值（沙盒重启后旧 id 会失效）；
- 成员在线→离线跃迁时自动唤醒；账号级 `auto_wake` 或全局 `muse_auto_wake` 可关闭；
- 一个 Muse 账号同一时间只应由一个保活方管理。不要和 muse2api 同时对同一账号调用
  `/api/session`，两边轮换 Cookie 会互相顶掉；
- 授权请求从 relay 服务器出口发出，不是导出 Cookie 的浏览器。出口 IP/地区被风控时
  会返回 403，可配 `muse_proxy_url` 或 `HTTPS_PROXY`；
- Cookie 用 `data_dir/muse-cookie.key`（0600）做 AES-GCM 加密，API 永不回显。
  **备份 data_dir 时连同该密钥一起备份**；密钥丢失后所有已授权账号需要重新粘贴 Cookie。

## MCP 网关（可选，ADR-0007）

配置文件采用 TOML 分段（完整示例见 `configs/config.toml.example`），未知字段会在启动时 fail-fast，用于提供**启动默认值与限流/超时/保留天数上限**；其中网关总开关、写总开关、单服务开关及读/写工具白名单也可在控制台 **MCP 网关** 页动态调整并持久化到 SQLite `settings`（无需重启生效）。禁止在配置中填入明文上游密钥，只能引用资源中心的 `secret:<name>`——在控制台「MCP 网关 → 服务」或「资源中心」配置对应密钥后立即加密生效，同样无需重启。

| 段 / 键 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `[mcp_gateway]` `enabled` | bool | `false` | 网关总开关默认值（可在控制台动态切换）；关闭时 `POST /mcp*` 直接返回 `503` |
| `upstream_timeout_secs` | int | `15` | 上游 HTTP 单次请求超时（1–120） |
| `gateway_timeout_secs` | int | `30` | 单次工具调用总超时（≥ `upstream_timeout_secs` 且 ≤ 600） |
| `rate_per_minute_per_peer` | int | `30` | 每主体每分钟调用上限（≥1） |
| `rate_per_hour_per_peer` | int | `600` | 每主体每小时调用上限（≥ 每分钟上限） |
| `max_rows_per_call` | int | `1000` | 单次返回行数上限（1–10000） |
| `audit_retention_days_read` | int | `90` | 读审计保留天数（0=不按天清理） |
| `audit_retention_days_write` | int | `180` | 写与审批审计保留天数（0=不按天清理） |
| `audit_max_rows` | int | `2000000` | `mcp_audit` 最大行数上限（0=不限） |
| `[mcp_gateway.services.<id>]` `enabled` | bool | `true` | 服务开关默认值（`adsense` / `bing-webmaster` / `ga`，可在控制台动态切换）；缺引用密钥时只标记未就绪并在配置密钥后即时激活 |
| `credential_ref` | string | 服务默认 | 仅允许 `secret:<name>`（如 `secret:GA_ADSENSE_ADC`、`secret:BING_WM_API_KEY`）；局部覆盖保留默认字段 |
| `allowed_tools` | string[] | `["*"]` | 该服务允许暴露的读工具短名白名单（非空，可在控制台动态调整） |
| `[mcp_gateway.write]` `enabled` | bool | `false` | 写工具总开关默认值（可在控制台动态切换） |
| `[mcp_gateway.write.<service>]` `allowed_tools` | string[] | 见示例 | 允许执行的写工具短名（必须显式列名，禁止 `"*"`；可在控制台动态勾选，默认 `bing-webmaster` 开放 4 个低风险写，`adsense`/`ga` 为空） |
| `batch_cap` | int | `100` | 批量 URL 上限（1–500；可在 `[mcp_gateway.write]` 设全局默认或按服务覆盖） |
| `approval_ttl_secs` | int | `600` | 批准后的执行窗口秒数（60–3600；可在 `[mcp_gateway.write]` 设全局默认或按服务覆盖） |
| `approval_pending_ttl_secs` | int | `86400` | 待审批超时秒数（3600–604800；可在 `[mcp_gateway.write]` 设全局默认或按服务覆盖） |
| `low_risk_write_per_hour` | int | `50` | 每主体每服务每小时低风险写次数上限（≥1；服务段 `0` 表示沿用全局） |
| `high_risk_write_per_hour` | int | `10` | 每主体每服务每小时高风险写执行次数上限（≥1；服务段 `0` 表示沿用全局） |
| `[mcp_gateway.keys]` `read_key_ttl_days` | int | `90` | 仅读外部 Key 默认有效期天数（1–3650） |
| `write_key_ttl_days` | int | `30` | 含写 scope 外部 Key 默认有效期天数（1–3650） |
| `per_tool_key_ttl_days` | int | `7` | 单一写工具外部 Key 默认有效期天数（1–3650） |
| `rotate_grace_secs` | int | `0` | 轮换旧 Key 宽限秒数（0–604800；`0` 表示立即吊销） |

## 环境变量（部署相关）

- `AGENT_RELAY_UPDATE_MODE` = `systemd` | `docker` | `unknown`：覆盖 Web 一键更新的部署模式自动探测。
  默认依据 `/.dockerenv` 与二进制路径（`/usr/local/bin/` 前缀视为 systemd 安装）；装在别处但由
  systemd 管理的服务（例如 `/opt/agent-relay/`）需显式声明，否则控制台会以“非 systemd 环境”为由
  禁用一键更新（只给出 docker 命令提示）。

## 最小生产配置

```toml
listen_addr = "auto"
port = 18789
data_dir = "/var/lib/agent-relay"
admin_password_hash = "$2a$10$..."  # agent-relay -hash '...' 生成
```

## 公网模式

```toml
public = true
tls_cert = "/etc/letsencrypt/live/relay.example.com/fullchain.pem"
tls_key  = "/etc/letsencrypt/live/relay.example.com/privkey.pem"
listen_addr = "0.0.0.0"
```

公网模式永远要求 TLS（DESIGN §7.3），绝不允许明文 HTTP 对外。
Tailscale ACL 仍是外层防线，服务端默认只绑 tailnet IP。

## Phase 4–5 运行时说明

- **Decision Gate** 没有独立配置项：`POST /tickets/{id}/decision-gate` 请求后，
  活跃 assignment 的租约自动暂停；`/admin/tickets/{id}/decision-gate` 批准时顺延剩余
  租约，拒绝时以 `decision_rejected` 结束 assignment 并取消 ticket。
- **Idempotency-Key** 是请求级可选开关，不需要配置。存储的 `idempotency_keys`
  按 `message_ttl_days` 清理（retention 统计键 `idempotency_keys_pruned`）；
  只有 2xx 响应会被缓存。
- **`/admin/health`** 额外暴露 `orchestration.pending_decision_gates`、
  `idempotency{replays_total,conflicts_total,stored_keys}` 与
  `receipts{rejections_total,by_code}`；`/admin/config` 额外暴露编排上限、
  SSE 写超时与预认证配额。
