# R3 控制台审批卡片：Codex review 修复报告（2026-11-28）

- 仓库：`/home/hatch/workspace/agent-relay-work`
- 分支：`feature/console-approval-card`（基于 `3904379`，同一分支新增 commit；未 merge/tag/部署）
- 审查依据：`~/workspace/codex/r3-review-2026-11-28.md`
- 修复范围：3 个 High + 5 个 Medium；Low 按用户要求 deferred，不修改
- 状态：代码与测试完成，最终验证结果见 §3

> 落盘说明：会话沙箱把仓库之外的 `/home/hatch/workspace/` 挂成只读，
> 用户指定的 `~/workspace/relay-console-approval-card-fix-2026-11-28.md`
> 无法写入（`touch` 返回 `Read-only file system`）。按任务允许的退路，
> 本报告落在仓库根目录同名文件：
> `agent-relay-work/relay-console-approval-card-fix-2026-11-28.md`。

## 1. 修复清单

| # | 发现 | 状态 | 改动位置 | 验证 |
|---|---|---|---|---|
| HIGH 1 | 老探针路由绕过卡片安全检查 | 已修 | `internal/gateway/gateway.go`、`internal/gateway/muse_chat.go`、`internal/muse/chat_probe.go` | 网关路由测试 + Muse wire helper 测试 |
| HIGH 2 | 撤销/换绑能跟已放行的决策抢跑 | 已修 | `internal/muse/chat_approvals.go`、`internal/muse/muse.go` | 并发串行化测试 + 整行保存测试 |
| HIGH 3 | 决策没限定在 waiting 状态 | 已修 | `internal/muse/chat_approvals.go` | waiting 准入/离窗/换 session 测试 |
| MEDIUM 1 | 审批元数据白名单 | 已修 | `internal/muse/chat_approvals.go`、`internal/web/ui/js/muse.js` | 解析投影测试 + JS 渲染测试 |
| MEDIUM 2 | 过期审批还能点 | 已修 | `internal/muse/chat_approvals.go`、`internal/web/ui/js/muse.js` | 过期视图/决策测试 + JS 测试 |
| MEDIUM 3 | 确认器在 job 结束时覆盖卡片状态 | 已修 | `internal/muse/chat_approvals.go` | 终态冻结测试 |
| MEDIUM 4 | 30 秒确认窗可能超时 | 已修 | `internal/muse/chat_approvals.go` | deadline 请求测试 |
| MEDIUM 5 | 撤销能被在途轮询/确认读操作撤销 | 已修 | `internal/muse/chat_approvals.go` | 撤销后不发布/不再拉取测试 |
| Low | 重复点击能开多个确认框 | **deferred（用户明确暂不修）** | `internal/web/ui/js/muse.js:1160`（未改动） | 未改 |

## 2. 每条发现的具体修复

### HIGH 1 — 老探针路由绕过卡片安全检查

**改了什么**

- 删除对外路由 `POST /admin/muse/chat/probe/decide`
  （`internal/gateway/gateway.go:243-247` 只保留只读
  `POST /admin/muse/chat/probe/approvals`，并注释说明变异路由已移除）。
- 删除 `handleAdminMuseChatProbeDecide`（原
  `internal/gateway/muse_chat.go:296`），因此该路径现在根本不由
  mux 注册，认证/未认证请求均不会到达任何决策代码。
- 把原先导出的 `Service.ProbeDecide(ctx, chatID, ...)`（会重新按
  chatID 解析 session）改成私有的
  `probeDecideOnSession(ctx, sess, ...)`（`internal/muse/chat_probe.go:94`）。
  它必须由调用方传入已经过卡片门控的 session；`DecideApproval` 是唯一
  调用方。导出的 `ProbeDecide` 已不存在，避免以后有人再接到 HTTP 上。
- 只读探针完全保留：`ProbeApprovals`（`chat_probe.go:54`）和
  `handleAdminMuseChatProbeApprovals` 未改行为；它仍然复用 job 的
  Noise 连接发 service 1 `GET /approvals`，不写审计、不写日志。

**怎么验证**

- `internal/gateway/muse_approvals_test.go:236`
  `TestMuseChatMutatingProbeRouteGoneAndReadOnlyProbeWorks`：
  在真实 loopback musetest Noise server + 已到 `waiting` 的 job 上，
  - 只读探针 `POST /admin/muse/chat/probe/approvals {probe:true}` 返回 200、
    `service=1`；
  - `POST /admin/muse/chat/probe/decide {probe:true,...}` 返回 404；
  - 上游 mock 的 `decideCalls` 仍为 0，证明确实没有 POST `/decide` 发出。
- `internal/gateway/muse_chat_test.go:196`
  `TestMuseChatReadOnlyProbeDefaultsOffAndStaysReachable`：
  默认关闭仍 403 `muse_probe_disabled`；`probe:true` 的未知 job 仍
  404 `unknown_chat`；变异路由带 admin 也是 404。
- `internal/muse/chat_probe_test.go:37`
  继续覆盖 `with_id`/`decision_only`/`empty` 三种 wire body、
  `allow_always`/非法 variant/非法 approval id/nil session 的私有
  helper 门控。

### HIGH 2 — 撤销/换绑能跟已放行的决策抢跑

**改了什么**

- 新增 `Service.approvalGate sync.RWMutex`
  （`internal/muse/muse.go:273-282`）：
  - 决策的“最终开关复查 + `approval_deciding` 审计 + 上游 POST”
    全程持读锁（`internal/muse/chat_approvals.go:1000-1085`）。
  - 撤销/换绑/重新授权/删除账号持写锁：
    `SetApprovalAccess`（`chat_approvals.go:1253`）、
    `Reauthorize`（`muse.go:531-536`）、`Update`（`muse.go:611-616`）、
    `Revoke`（`muse.go:652-657`）。
  - 锁顺序固定为 `opMu -> approvalGate -> chatMu -> job.mu`，避免死锁。
- `SetApprovalAccess` 现在先取 `opMu`，再取 `approvalGate` 写锁，最后
  只更新 `approval_enabled` 这一列并写审计；不再有“读旧行→整行写”的
  窗口。关闭时在同一个写锁临界区内 `clearApprovalsForAccountLocked`。
- 所有 `SaveMuseAccount`（整行）调用都在 `opMu` 下（keepalive、wake、
  reauthorize、update、chat prepare），而 `SetApprovalAccess` 也取
  `opMu`，所以整行保存不会用旧 `approval_enabled` 覆盖开关。
- 审计顺序保持原设计：最终复查通过后先写
  `muse.chat.approval_deciding`（写失败 503 且不发上游），再调用上游，
  最后写 `muse.chat.approval_decided`。

**怎么验证**

- `internal/muse/chat_approvals_test.go:832`
  `TestChatApprovalRevocationWaitsForInFlightDecision`：
  上游 POST 被阻塞时发起关闭开关，断言撤销请求在 POST 返回前不完成；
  释放后决策 2xx、撤销完成、快照清空、开关为 false。
- `internal/muse/chat_approvals_test.go:881`
  `TestChatApprovalPeerRebindWaitsForInFlightDecision`：
  上游 POST 阻塞时发起 peer 换绑到 `bob`，断言换绑等待；释放后
  换绑完成、`peer_id=bob` 且 `approval_enabled=false`。
- `internal/muse/chat_approvals_test.go:937`
  `TestChatApprovalAccessUpdateSerializesWithWholeRowSave`：
  用一个在 `SaveMuseAccount` 处阻塞的 store wrapper 让 `Update` 持有
  `opMu`，再并发 `SetApprovalAccess(true)`；断言后者被阻塞，释放后
  最终 `approval_enabled=true`，证明旧整行保存没有覆盖开关。
- `internal/muse/chat_approvals_test.go:788`
  `TestChatApprovalDecisionRejectsRevocationDuringFetch`：
  决策还在拉列表时关开关，决策到最终门控时返回 403
  `muse_approval_access_required`，没有 POST。

### HIGH 3 — 决策没限定在 waiting 状态

**改了什么**

- 新增 `chatApprovalTarget`（`chat_approvals.go:823` 起）和
  `activeWaitingApprovalTarget`（`chat_approvals.go:864`）：
  - 准入时要求 `Status == ChatStatusWaiting`；`preparing`/`sending`/
    `confirming` 返回 409 `chat_not_waiting`。
  - 在 job 锁内一次性捕获 `session`、`resolvedSID`、本轮
    `message_id`/`tool_call_id` 集合，后续关联只用这份快照。
  - 列表拉取使用捕获的 `probe` session，不再调用
    `job.currentSession()` 或按 chatID 重新解析 session。
- 最终门控（持 `approvalGate` 读锁）再次调用
  `target.current()`：复查 job 仍 `waiting`、未取消、`session` 指针和
  `resolvedSID` 均未变；变化则 409 `chat_not_waiting` 或
  `chat_not_active`，绝不发上游。

**怎么验证**

- `internal/muse/chat_approvals_test.go:676`
  `TestChatApprovalDecisionRequiresWaitingStatus`：三种非 waiting
  非终态都 409 `chat_not_waiting`，且上游调用数为 0。
- `internal/muse/chat_approvals_test.go:697`
  `TestChatApprovalDecisionPinsSessionAcrossFetch`：列表请求阻塞时把
  `job.session` 换成另一个 transport session（同一 sid）；释放后决策
  返回 `ErrChatNotActive`，旧 session 没有 POST，新 session 也没有任何调用。
- `internal/muse/chat_approvals_test.go:745`
  `TestChatApprovalDecisionRejectsLeavingWaitingDuringFetch`：列表请求
  阻塞时把 job 改成 `confirming`；释放后 409 `chat_not_waiting` 且无 POST。

### MEDIUM 1 — 审批元数据白名单

**改了什么**

- `ChatApprovalView.Display` 字段和整个自由文本解析链删除：
  `decodeChatApproval` 不再读取 `display`/`display_name`
  （`chat_approvals.go:193` 起），`approvalDisplayLabel`/
  `sanitizeApprovalLabel` 删除。卡片动作行只显示经过
  `sanitizeApprovalMethod` 白名单校验的 method（网络目标另由
  `approvalNetworkOrigin` 只生成 `scheme://host`）。
- scope 键改为严格 allowlist：
  `approvalScopeKeyAllowed` + `approvalScopeKeyNames`
  （`chat_approvals.go:306`）；嵌套 `scope` 只复制 allowlist 内的键，
  `sortedApprovalKeys` 也只输出 allowlist 内的键，不再用短 denylist。
- `decodeChatApproval` 还会拒绝不匹配 `^[A-Za-z0-9._:-]{1,256}$` 的
  `approval_id`，避免任意上游文本进入卡片 id 字段。
- `internal/web/ui/js/muse.js:930` 的 `approvalActionText` 只渲染
  method，不再回退渲染 `display`，形成前后端双重过滤。

**怎么验证**

- `internal/muse/chat_approvals_test.go:95`
  解析测试的 compact scope 额外注入
  `observed_command`/`weird_key`，断言 `ScopeKeys` 只剩
  `message_id,session_scope_id,thread_id,tool_call_id`，序列化后的 JSON
  不包含 `label_text`、`POST httpbin.org`、`weird_key`、
  `unexpected`、`curl secret`、`observed_command` 等。
- `internal/web/ui/_muse-approval-card.test.mjs` 断言卡片 HTML 不含
  `POST httpbin.org` 自由文本，且没有变化时按钮/只读行为不受影响。

### MEDIUM 2 — 过期审批还能点

**改了什么**

- 新增 `chatApprovalStateExpired = "expired"` 和
  `approvalExpiredAt`（`chat_approvals.go:576`）。
- `buildApprovalViews`（`chat_approvals.go:580`）在 card 构建时检查
  `request_expires_at_ms`；上游仍 `pending` 但已过期时投影为
  `state=expired`、`actionable=false`，卡片只读。
- `DecideApproval` 在重新拉取后检查一次过期
  （`chat_approvals.go:999` 附近），并在最终门控、发上游之前再检查一次
  （`chat_approvals.go:1025` 附近）；过期返回 409 `approval_expired`，
  不写 `approval_deciding`、不发上游，并通过
  `markApprovalExpired`（`chat_approvals.go:1505`）把只读 expired 卡片
  投影到 job 视图。
- 前端原本已有 `expired` 文案和“非 pending 不渲染按钮”的分支；
  另外补了 `approval_expired` 错误码中文文案
  （`internal/web/ui/js/muse.js:747`）。

**怎么验证**

- `internal/muse/chat_approvals_test.go:982`
  `TestChatApprovalExpiredIsReadOnlyAndRejected`：
  - `buildApprovalViews` 对过期记录返回 `state=expired` 且
    `actionable=false`；
  - `DecideApproval` 对过期记录返回 409 `approval_expired`，上游 POST
    数为 0；
  - 决策被拒后 job 视图里有一张 `state=expired` 的只读卡片。
- `internal/web/ui/_muse-approval-card.test.mjs` 增加 expired 卡片
  无按钮且显示“审批已过期”的断言。

### MEDIUM 3 — 确认器在 job 结束时覆盖卡片状态

**改了什么**

- `confirmApprovalDecision`（`chat_approvals.go:1122`）在循环开头和
  sleep 之后检测到 job 终态时直接 `return`，不再走“break 后无条件写
  `unconfirmed`”的路径。
- 新增 `ChatJob.finalizeApprovalState`
  （`chat_approvals.go:1555`）：在同一个 `job.mu` 临界区内检查
  `isChatTerminal(j.Status) || j.Canceled` 并更新状态，终态时返回 false
  且不写。确认器最后一步改为调用它，终态检查与状态写入原子化。

**怎么验证**

- `internal/muse/chat_approvals_test.go:1033`
  `TestChatApprovalConfirmerDoesNotOverwriteTerminalState`：
  启动确认器，20ms 后把 job 置为 `timeout`，等待确认器退出后断言
  卡片仍为 `submitted`，没有被写成 `unconfirmed`。

### MEDIUM 4 — 30 秒确认窗可能超时

**改了什么**

- 新增 `fetchChatApprovalRecordsWithin(ctx, job, timeout)`
  （`chat_approvals.go:740`）：确认器把“剩余窗口”作为本次列表请求的
  timeout，并用 `context.WithDeadline(..., deadline)` 再包一层。
- 确认器循环：
  - 每次 sleep 前计算剩余时间；
  - 列表请求后用 `time.Now().After(deadline)` 检查，超时立即停；
  - 跳过超时后的 history 请求；
  - `approvalAgentContinued`（`chat_approvals.go:1209`）也按剩余时间
    设置 history context timeout。
- deadline 之后只允许最后一次本地状态写入（不是网络请求），用于把
  卡片落成 confirmed/unconfirmed。

**怎么验证**

- `internal/muse/chat_approvals_test.go:1071`
  `TestChatApprovalConfirmerBoundsRequestsByDeadline`：
  把窗口缩短到 200ms，让列表请求阻塞到 `ctx.Done()`，断言：
  - 列表请求拿到的 deadline 不超过确认窗口；
  - 确认器在 1s 内返回（旧实现会按固定 2s poll timeout 拖长）；
  - deadline 之后没有 history 读取。

### MEDIUM 5 — 撤销能被在途轮询/确认读操作撤销

**改了什么**

- `approvalGate` 的读侧不只用于决策：轮询发布
  （`pollApprovals`，`chat_approvals.go:692`）、冲突/刷新发布
  （`refreshApprovalsForJob`，`chat_approvals.go:782`）、确认器最终
  状态写入（`chat_approvals.go:1200` 附近）都持读锁，并在锁内再次检查
  `chatApprovalEnabled`；开关已关时直接清空快照、不发布。
- `refreshApprovalsForJob` 在拉取前也先检查开关，开关关了就既不为显示
  拉取、也不发布已拉到的结果；拉取后在读锁内复查一次。
- 确认器在 sleep 后、列表请求后、history 请求后都检查开关；撤销后停止
  一切后续读取。
- `SetApprovalAccess`/`Reauthorize`/`Update`/`Revoke` 在写锁内清空
  快照（`clearApprovalsForAccountLocked`），写锁会等待在途读侧发布完成，
  因此撤销后不会出现“清空 → 在途读又 setApprovals”的窗口。

**怎么验证**

- `internal/muse/chat_approvals_test.go:1132`
  `TestChatApprovalRefreshDoesNotPublishAfterRevocation`：
  刷新列表请求阻塞时撤销开关；释放后断言 job 快照仍为空。
- `internal/muse/chat_approvals_test.go:1177`
  `TestChatApprovalConfirmerStopsFetchingAfterRevocation`：
  确认器启动后立即撤销；断言确认器在 2s 内退出且从未发过
  `GET /approvals`。

### Low — deferred

- `internal/web/ui/js/muse.js:1160` 的重复点击/多确认框问题按用户要求
  本次不修，未改动相关逻辑；行为保持原样。

## 3. 测试与验证

运行环境：Go `/home/hatch/sdk/go/bin/go`；默认 GOCACHE 被沙箱拒绝，
使用 `GOCACHE=$PWD/.gocache`（不改变编译/测试语义）。

```text
gofmt -l <changed .go files>                         # 无输出
/home/hatch/sdk/go/bin/go vet ./...                  # exit 0
/home/hatch/sdk/go/bin/go build ./...                # exit 0
/home/hatch/sdk/go/bin/go test ./... -count=1        # 全部 ok
make test-ui-js                                      # 10 个 test file 全部通过
git diff --check                                     # exit 0
```

补充验证：

```text
go test -race ./internal/muse/ ./internal/gateway/ \
  -run 'TestChatApproval|TestChatProbe|TestMuseChatMutatingProbe|TestMuseApproval' -count=1
# 通过（用于检查新增并发测试的锁使用；非 CI 必跑项）
```

完整验证日志：`agent-relay-work/.gocache/final-verify.log`（`FINAL_STATUS=0`）；
race 日志：`agent-relay-work/.gocache/race-approvals.log`（`race_exit=0`）。
`.gocache/` 已被 `.gitignore` 忽略，不进入提交。

测试全部使用 fake session 或 loopback musetest Noise server：
- 没有调用生产探针、没有访问生产；
- 没有做真实 `allow_once`/`deny`；
- 没有读真实凭证/token；没有发真实 Muse 消息。

## 4. 未能完全修掉的部分 / 已知边界

1. **Low（重复确认框）按用户要求 deferred**：未改动
   `internal/web/ui/js/muse.js:1160` 的点击/确认流程。用户明确本次不修。
2. **HIGH 1 选择“删除”而不是“重路由”**：变异探针路由已彻底移除
   （404），只读探针保留。P2 的 wire-level 决策 helper 仍存在，但已私有化
   且只能由 `DecideApproval` 传入已校验的 session 调用；没有第二个对外
   决策入口。
3. **撤销/换绑等待在途决策**：`approvalGate` 的写侧会等待已经在
   “最终复查 + 上游 POST”中的决策完成；极端情况下撤销请求最多等到
   探针/上游超时（约 20s）。这是为保证“已放行决策不会在撤销后继续”
   所做的有意取舍。
4. **整行保存的约束**：当前所有 `SaveMuseAccount` 调用都在 `opMu` 下，
   且 `SetApprovalAccess` 也取 `opMu`，因此开关不会被旧整行写覆盖。
   未来如果新增绕过 `opMu` 的整行写，必须同时取 `approvalGate` 写锁或
   改成窄列更新，否则会重新引入覆盖风险；已在代码注释中记录锁顺序。
5. **过期判定使用服务端时钟 + 上游 `request_expires_at_ms`**：上游仍是
   最终事实来源；如果上游在过期后仍返回 `pending`，控制台会按 expired
   只读处理并拒绝决策，但不会自动 cancel 上游审批。
6. **没有做 staging 真实演练**：按任务硬约束，本次未做任何真实
   allow_once/deny，也没有验证真实上游 `tool_call_id` 在 history 中的
   匹配；该事项仍属于实现报告 §5 的下一步。
7. **确认窗口的最终本地写入可能发生在 deadline 之后几毫秒**：deadline
   约束的是网络请求；最后一次 `finalizeApprovalState` 不是请求，用于把
   卡片落成 confirmed/unconfirmed，属于有意的收尾。

## 5. 约束声明

- 未 merge、未 tag、未部署、未 ssh 生产。
- 未访问生产、未做真实 allow_once/deny、未调用生产探针。
- 所有测试使用 fake session 或 loopback musetest Noise server。
- 修改在同一分支 `feature/console-approval-card`，作为新 commit 提交。
