# dsh xiaoa 卡死产品级修复：阶段 1（P0）+ P2 实施报告

- 状态：**已完成（本地分支，未 push / 未 merge / 未打 tag / 未部署）**
- 分支：`feature/approval-orphan-alert-p0`
- 基线：`be03ae9`（v1.18.4；开工前已核对 `git rev-parse HEAD`）
- 工作目录：`~/workspace/agent-relay-work`
- 范围：Codex 计划阶段 1（P0 审批待处理提醒 + 超时告警闭环）+ 阶段 6 的 P2（清理字面 `main`）
- 未做：阶段 2–5、D（发送前拦截）、任何审批决策逻辑/`DecideApproval` 准入/既有开关默认值变更
- 安全边界：全程纯本地仓库工作；未 SSH 到 VPS、未访问生产、未使用任何密码

---

## 0. TL;DR

1. **P0 告警闭环**：成功读取 `/approvals` 时记录 job 级最后观察时间，并给每张卡记录最后观察/首次可决策时间；job 赢得终态转换后，由 `auditOutcome` 对“最后一次观察为 pending、未过期、有关联、本地未提交”的卡写一次 `muse.chat.approval_orphaned`。文案明确 `warning=last_observed_pending_upstream_unknown`，不声称“仍在 Muse 待处理”。写失败只记日志/进程内指标，不阻断释放；可用 `muse_approval_orphan_notify=false` 单独关闭，`muse.chat.timeout` 审计不变。
2. **P0 UI**：卡片同屏显示“中继可处理至”（job 预算截止）和“Muse 审批到期”（上游绝对到期）；首次可决策提示一次，Muse 到期前 5 分钟再提醒一次；冻结文案改为“中继已停止等待。上次查看时此审批待处理，请到成员 Muse 核对；不要连续重发”，并明确“当前上游状态未知”。
3. **P2**：`StartChat`/`ChatThread` 共用外部 session 校验；字面 `main` 返回 400 `reserved_session_id`，不创建 job、不打开 Noise 会话、不静默改投主聊天。拒绝时写 `muse.chat.rejected ... sent=no`。线程 `sessions[]` 过滤 `main`，但真实 side chat（包括已 timeout 的）继续保留。
4. **P2 UI**：下拉、当前选项回填、手工设置、发送四处统一处理 `main`；提示“主聊天请选择主聊天项，side chat 请填实际 ID”；发送前明确“本次未发送”，与 `delivery_unknown` 的“此前投递未知”区分。
5. **验证**：`go vet ./...`、`go build ./...`、`go test ./...`、`make test-ui-js` 全部通过；新增要求的 6 个回归测试及 UI 双截止时间用例。

---

## 1. 改动文件清单

### 生产代码

| 文件 | 改动 |
|---|---|
| `internal/muse/chat_approvals.go` | 卡片新增 `last_observed_at_ms` / `first_actionable_at_ms`；成功发布时记录 `approvals_observed_at_ms`；终态孤儿分类与一次性告警（含指标/日志）；缓存投影保留观察字段 |
| `internal/muse/chat_jobs.go` | `StartChat` 使用共享 session 校验并写拒绝审计；`ChatJob` 保存观察时间/告警去重标记；`auditOutcome` 在赢家路径触发一次性告警；timeout 审计增加观察/卡数；job 快照投影 `approvals_observed_at_ms` |
| `internal/muse/chat_thread.go` | `ChatThread` 使用共享校验；`sessions[]` 过滤保留字 `main`，真实 side chat（含 timeout）保留；thread job 投影观察时间 |
| `internal/muse/muse.go` | `Options.DisableApprovalOrphanNotify`；进程内告警成功/失败计数 |
| `internal/config/config.go` | 新配置项 `muse_approval_orphan_notify`（默认 `true`）及 known-key 白名单 |
| `cmd/agent-relay/main.go` | 把配置项接到 Options（`DisableApprovalOrphanNotify: !cfg.MuseApprovalOrphanNotify`） |
| `internal/web/ui/js/muse.js` | 双截止时间、首次可决策/临近到期提示、冻结文案、`reserved_session_id` 文案、四处统一处理 `main` |
| `internal/web/ui/style.css` | 双截止时间/首次/临近提示样式 |

### 测试

| 文件 | 新增 |
|---|---|
| `internal/muse/chat_approvals_test.go` | `TestTimeoutEmitsOrphanWarningOnce`、`TestOrphanWarningSkipsUnboundExpiredAndSubmitted`、`TestApprovalPollFailureIsNotEmptyList`（含关闭通知仍保留 timeout 审计、空列表 vs 从未读取断言）；额外 `TestOrphanWarningFailureCountsWithoutBlocking` 验证写审计失败只计数/不阻塞 |
| `internal/muse/chat_jobs_test.go` | `TestReservedMainRejectedBeforeOpeningSession` |
| `internal/muse/chat_thread_test.go` | `TestThreadOmitsLiteralMainButKeepsVerifiedSideChat` |
| `internal/web/ui/_muse-approval-card.test.mjs` | 双截止时间、首次可决策、临近到期、冻结文案、保留字文案/helper 用例 |

### 文档/配置示例

| 文件 | 改动 |
|---|---|
| `configs/config.toml.example` | `muse_approval_orphan_notify = true` 及注释 |
| `docs/CONFIG.md` | 新配置项说明 |
| `docs/MUSE-CHAT.md` | 保留字、双时钟、冻结文案、孤儿告警/关闭开关 |
| `docs/API.md` | `reserved_session_id`、sessions 过滤、观察字段、孤儿告警 |

### diff stat（提交前工作树）

```text
 cmd/agent-relay/main.go                      |   2 +
 configs/config.toml.example                  |   4 +
 docs/API.md                                  |   7 +-
 docs/CONFIG.md                               |   1 +
 docs/MUSE-CHAT.md                            |   5 +-
 internal/config/config.go                    |   9 +-
 internal/muse/chat_approvals.go              | 153 ++++++++++++++++++-
 internal/muse/chat_approvals_test.go         | 248 +++++++++++++++++++++++++++
 internal/muse/chat_jobs.go                   |  83 ++++++++++-
 internal/muse/chat_jobs_test.go              |  36 +++++
 internal/muse/chat_thread.go                 |  25 +++-
 internal/muse/chat_thread_test.go            |  46 ++++++
 internal/muse/muse.go                        |  26 +++-
 internal/web/ui/_muse-approval-card.test.mjs |  36 ++++-
 internal/web/ui/js/muse.js                   | 161 +++++++++++++++++---
 internal/web/ui/style.css                    |  12 +-
 16 files changed, 800 insertions(+), 54 deletions(-)
```

---

## 2. P0：审批待处理提醒 + 超时告警闭环

### 2.1 观察时间与首次可决策时间

- `ChatApprovalView` 新增：
  - `last_observed_at_ms`：最近一次成功 `/approvals` 列表读取返回该卡的时间。
  - `first_actionable_at_ms`：控制台第一次把该卡投影为可决策的时间；跨刷新单调保留。
- `ChatJob` 新增 `approvalsObservedAtMS`：最近一次成功读取（**包括读到空列表**）的时间。`0` 明确表示“从未成功读取”，与“成功读到空列表”区分。
- 写入点在 `publishApprovalViews → setApprovalsIfWaiting → setApprovalsLocked`（成功列表读取的唯一发布门）：
  - 每张返回卡刷新 `last_observed_at_ms`；
  - 保留已有 `first_actionable_at_ms`，首次 `Actionable=true` 时写入当前观察时刻；
  - job 级 `approvals_observed_at_ms` 在同一 job 锁临界区更新。
- 读取失败（网络、非 2xx、解析失败）不发布空列表、不推进观察时间；失败退避逻辑不变。
- job/thread 快照均投影 `approvals_observed_at_ms`，可直接区分“没读过”和“读过且为空”。

### 2.2 终态一次性孤儿告警

- `finish` 仍是唯一终态转换点：只有 `finish` 返回 `true` 的赢家才进入 `auditOutcome`。
- `auditOutcome` 在写完原终态审计（含 `muse.chat.timeout`）后调用 `maybeAuditApprovalOrphan`；同一 job 由 `approvalOrphanWarned` 去重，保证终态只写一次。
- 分类规则（`classifyApprovalOrphans`）：
  - 只考虑 `pending`（状态缺失也不猜测）；
  - 必须已知绝对到期时间且 `now < request_expires_at_ms`；缺失/过期都跳过；
  - 必须有关联：`association=round` 或 `association=session`；`unassociated` 跳过；
  - 本地 `state` 已是 submitted/confirmed/unconfirmed/conflict/failed 的跳过；
  - 审计同时记录 `actionable` 数量：session 级只读卡仍会提示去成员 Muse 核对，但不宣称控制台可决策。
- 审计行：`muse.chat.approval_orphaned`，actor=`system`，detail 只含元数据（chat/account/peer/terminal/approval_id/association/expiry/观察时间），不含 payload/命令/路径/文本。
- 文案边界：
  - detail 固定包含 `warning=last_observed_pending_upstream_unknown` 与 `no_resend=1`；
  - 不写“still pending”之类断言；
  - 卡片冻结文案明确“最后一次观察为 pending，当前上游状态未知”。
- 失败处理：`AppendAudit` 失败只 `log.Printf` 并递增 `approvalOrphanFailures`；成功递增 `approvalOrphanWarnings`；不影响 `finish` 已完成的终态，也不额外重试/阻塞释放。
- 独立开关：`muse_approval_orphan_notify`（默认 `true`）。关闭只跳过孤儿提醒；测试验证 `muse.chat.timeout` 仍写入。

### 2.3 UI 双时钟与冻结文案

- 卡片头部分两行：
  - `中继可处理至 <job.deadline_at>`；
  - `Muse 审批到期 <request_expires_at_ms>`。
  - 两者分别由 1s tick patch，互不覆盖；job 截止后显示“已停止等待”。
- 首次可决策：
  - 卡片出现静态提示“此审批自 … 起可在此决策；请在‘中继可处理至’之前提交”；
  - 同时按 approval id 只弹一次 toast，文案带两个截止时间。
- 临近到期：
  - `APPROVAL_NEAR_EXPIRY_SEC = 300`；剩余 ≤5 分钟时显示卡片内 warning，并按 approval id 只提醒一次；
  - 只针对上游 `request_expires_at_ms`，不把 job 预算误当审批到期。
- 冻结文案：
  - 主句：`中继已停止等待。上次查看时此审批待处理，请到成员 Muse 核对；不要连续重发。`
  - 追加：`告警：最后一次观察为 pending，当前上游状态未知。` + 最后成功观察时间；
  - 不再出现“审批仍在 Muse 待处理”。
- 已提交/已确认等非 pending 冻结卡沿用“卡片只读，最终状态以成员 Muse 为准”，不复用 pending 的告警主句。

---

## 3. P2：清理字面 `main`

### 3.1 后端共享校验

- `chatReservedSessionID = "main"`。
- `normalizeExternalChatSessionID`：
  - 空值 = 主聊天（合法）；
  - 精确字面 `main` = 400 `reserved_session_id`（按 Codex“精确过滤”，不把 `Main`/`s_main` 一并拒绝）；
  - 其他值仍按 `^[A-Za-z0-9._:-]{1,128}$` 校验，失败 400 `invalid_session_id`。
- `StartChat` 与 `ChatThread` 都调用同一函数：
  - `StartChat` 在创建 job / 打开会话前返回，不占用 lease/容量；
  - `ChatThread` 在读取 peer/job 前返回，不静默当作主聊天。
- 诊断：`StartChat` 拒绝时写 `muse.chat.rejected`，detail 为 `peer=… session=reserved_main|invalid stage=admission error_class=… sent=no`；不记录原始非法字符串。`ChatThread` 拒绝时写只含 class 的日志。
- `sessions[]` 只过滤字面 `main`；真实 side chat 不因状态进入 timeout 而消失（thread view 仍返回该 job，session 仍列出）。

### 3.2 UI 四处一致处理

1. **下拉**：过滤 `sessions[]` 中的 `main`；当前值若为保留字则回落到主聊天项。
2. **当前选项回填**：`sessions[]` 不含当前值时补选项，但保留字不补；选中的值使用清洗后的 `current`。
3. **手工设置**：`switchChatSession` 对 `main` 显示固定提示并返回 `false`；设置对话框保持打开，便于改正；非法字符同样不被接受。
4. **发送**：`sendChatPage` 在 API 调用前检查保留字，直接显示“本次未发送：主聊天请选择主聊天项，side chat 请填实际 ID”，保留输入文本，不发请求。

此外：
- 旧链接 `#muse-chat?peer=…&session=main` 进入时先显示明确错误，再移除 hash 中的 `session=main` 并以空 session 加载主聊天；不是静默改投。
- 服务端仍会兜底返回 400；UI 的 `reserved_session_id` 文案与手工设置使用同一句提示。
- “此次确定未发送”用 `reserved_session_id` / `muse.chat.rejected ... sent=no`；历史 `muse.chat.delivery_unknown` 的“投递未知：消息可能已发出”保持不变，两类不混用。

---

## 4. 测试结果

环境：`~/sdk/go/bin/go`（go1.27.4 linux/amd64）、node v24.22.1。沙盒的 `~/.cache/go-build` 只读，验证时使用仓库内 `GOCACHE=$PWD/.gocache GOMODCACHE=$PWD/.gomodcache`；这不影响仓库产物。

### 4.1 必须新增的回归测试（全部通过）

```text
=== RUN   TestTimeoutEmitsOrphanWarningOnce
--- PASS: TestTimeoutEmitsOrphanWarningOnce (0.16s)
=== RUN   TestOrphanWarningSkipsUnboundExpiredAndSubmitted
--- PASS: TestOrphanWarningSkipsUnboundExpiredAndSubmitted (0.03s)
=== RUN   TestApprovalPollFailureIsNotEmptyList
--- PASS: TestApprovalPollFailureIsNotEmptyList (0.19s)
=== RUN   TestReservedMainRejectedBeforeOpeningSession
--- PASS: TestReservedMainRejectedBeforeOpeningSession (0.02s)
=== RUN   TestThreadOmitsLiteralMainButKeepsVerifiedSideChat
--- PASS: TestThreadOmitsLiteralMainButKeepsVerifiedSideChat (0.02s)
=== RUN   TestOrphanWarningFailureCountsWithoutBlocking
--- PASS: TestOrphanWarningFailureCountsWithoutBlocking (0.00s)
```

覆盖点：

- `TestTimeoutEmitsOrphanWarningOnce`：真实 job 流程进入 timeout；断言只写 1 条 `muse.chat.approval_orphaned`、包含 `observed=present`/`candidates=1`/`ids=ap_1`/`warning=last_observed_pending_upstream_unknown`/`no_resend=1`，不包含 `still_pending`；等待多个轮询周期后仍只有 1 条；成功指标为 1。
- `TestOrphanWarningSkipsUnboundExpiredAndSubmitted`：4 张卡（1 张可告警 + unassociated/expired/submitted 各 1）只告警 1 张，跳过项不进入 ids；重复调用不重复写；`DisableApprovalOrphanNotify=true` 时不写孤儿行，但 `muse.chat.timeout` 仍写且含观察字段。
- `TestApprovalPollFailureIsNotEmptyList`：先成功发布 `ap_1`，再把 `/approvals` 切到 503；失败轮询不抹掉卡、不推进 `approvals_observed_at_ms`；分类器对 `observedAtMS=0` 返回 `never`、对成功空列表返回 `empty`。
- `TestReservedMainRejectedBeforeOpeningSession`：400 `reserved_session_id`；fake gateway `Open` 次数为 0；无 job/lease；`muse.chat.rejected` 含 `sent=no`。
- `TestThreadOmitsLiteralMainButKeepsVerifiedSideChat`：主线程 jobs 只有真正的主聊天 job；`sessions[]` 不含 `main`、含已 timeout 的真实 side chat；`ChatThread("alice","main")` 400。
- `TestOrphanWarningFailureCountsWithoutBlocking`：告警审计写入失败时 helper 在 2s 内返回，失败计数 +1、成功计数不变，不阻塞终态路径。
- `_muse-approval-card.test.mjs`：同屏两个截止时间、`data-approval-relay-deadline`/`data-approval-expires` 独立、首次可决策提示、临近到期 helper、冻结文案不再断言“仍在 Muse”、保留字 helper/文案。

### 4.2 全量门槛

```text
== go vet ./... ==
VET_EXIT=0
== go build ./... ==
BUILD_EXIT=0
== go test ./... ==
ok   github.com/AlixWang/agent-relay/...（所有包通过）
TEST_EXIT=0
== make test-ui-js ==
node internal/web/ui/_command-state.test.mjs ... 所有 _*.test.mjs 通过
UI_EXIT=0
```

说明：上述全量命令在最终代码上重跑后通过（见 §9 提交记录）；新增用例之外，原有 `internal/muse`、`internal/gateway`、`internal/config`、`internal/web` 等测试均未回归。另对新增的 P0/P2 场景运行 `go test -race ./internal/muse -run '…' -count=1`，通过。

---

## 5. 如何验证

### 5.1 命令

```bash
cd ~/workspace/agent-relay-work
git switch feature/approval-orphan-alert-p0

export GOCACHE=$PWD/.gocache GOMODCACHE=$PWD/.gomodcache
~/sdk/go/bin/go vet ./...
~/sdk/go/bin/go build ./...
~/sdk/go/bin/go test ./...
make test-ui-js
```

### 5.2 行为自检

1. **保留字**：
   - `POST /admin/muse/chat {peer_id:"alice", text:"x", session_id:"main"}` → 400 `reserved_session_id`；审计出现 `muse.chat.rejected ... sent=no`；无新 job。
   - 打开 `#muse-chat?peer=alice&session=main` → 页面显示“主聊天请选择主聊天项，side chat 请填实际 ID”，hash 中 `session=main` 被移除；手动设置输入 `main` 时对话框不关闭。
2. **双时钟**：
   - 在 `waiting` job 的审批卡上应同时看到“中继可处理至 …”和“Muse 审批到期 …”，二者倒计时不同步。
   - 首次可决策时卡片有“此审批自 … 起可在此决策”，并只弹一次提示；审批剩余 ≤5 分钟时卡片出现一次临近提醒。
3. **终态冻结**：
   - 让 job 进入 timeout 且最后一次读取仍有 pending 卡；卡片显示“中继已停止等待。上次查看时此审批待处理，请到成员 Muse 核对；不要连续重发。”与“当前上游状态未知”，不再显示“审批仍在 Muse 待处理”。
   - 审计按 action 查询：

```sql
SELECT seq, ts, actor, action, detail
FROM audit_log
WHERE action = 'muse.chat.approval_orphaned'
ORDER BY seq DESC LIMIT 5;
```

应看到每个终态 job 最多一行，detail 含 `warning=last_observed_pending_upstream_unknown`、`no_resend=1`、`observed=present|empty|never`、`candidates=…`。

4. **关闭通知**：配置 `muse_approval_orphan_notify = false` 后重跑同样场景；`muse.chat.timeout` 仍在，`muse.chat.approval_orphaned` 不新增。
5. **线程列表**：调用 `GET /admin/muse/chat/thread?peer_id=...`，`sessions[]` 不含 `main`；让一个真实 side chat 进入 timeout 后，该 ID 仍在列表中。

---

## 6. 明确没做

- **Codex 阶段 2–5 全部未做**：连接租约修复、跨连接重新核验、原轮次证据 store、受控 `allow_once`/审批恢复写入口、未知提交确认。
- **D（发送前拦截）未做**：没有根据旧审批/旧轮次阻断新的 `chat.stream`；只做了 P2 的保留字校验和提示。
- **未改审批决策逻辑**：`DecideApproval`、准入、eligibility、Option C、`allow_*` 选项、开关默认值均保持原样。
- **未生成新 schema/migration**：所有新观察字段都在内存 job 快照中，job 1h GC 语义不变。
- **未做真实上游/staging 契约验证**：本次是纯本地代码 + 单元/集成测试，未连接 Muse 生产，未验证跨连接可见性、审批到期行为或 cancel 效果。
- **未 push / merge / tag / 部署 / SSH**。

---

## 7. 与 Codex 计划/任务书的偏差及理由

1. **孤儿告警对所有终态生效，而不仅是 timeout。**
   - 任务书写“`finish`/`auditOutcome` … 终态只发一次”，Codex 也强调终态唯一写入点。实现按“任何终态赢家”触发，分类仍只对 pending/未过期/有关联/未提交的卡告警；因此 timeout、cancel、failed 等只要最后一次观察有可介入卡都会留痕。
   - 理由：终态冻结都会让卡片失去可决策入口，孤儿风险不限于 timeout；同时避免为不同终态维护第二套去重逻辑。

2. **关联条件采用 `association=round|session`，不以控制台 `Actionable` 为唯一门槛。**
   - session 级只读卡（例如 `session_only`）仍可能是阻塞上游 turn 的 pending 审批；告警文案让操作者去成员 Muse 核对，而不是声称控制台能决策。
   - 审计额外记录 `actionable=N`，需要严格统计控制台可决策数量时仍可用。这样不会漏掉“只能去原生 Muse 处理”的卡。

3. **新增配置开关 `muse_approval_orphan_notify`（默认 true）。**
   - 任务要求“可单独关闭通知，保留 timeout 审计”；Codex 未指定配置形状。采用部署配置 + `Options.DisableApprovalOrphanNotify` 双层，默认不改变既有 timeout 行为。
   - 这不是修改任何既有开关默认值；是新开关，默认保留现有审计能力。

4. **新增拒绝审计 action `muse.chat.rejected` 与错误码 `reserved_session_id`。**
   - 用于“保留失败记录供诊断”和“此次确定未发送 vs 此前投递未知”的区分；不记录原始非法字符串，只记 class/错误码/sent=no。

5. **增加 `approvals_observed_at_ms` 到 job/thread 快照。**
   - 任务要求“空列表与从未成功读取须可区分”；仅靠 `approvals[]` 为空无法区分。该字段是纯元数据，不新增表/不持久化。

6. **文档同步了 `docs/API.md`、`docs/MUSE-CHAT.md`、`docs/CONFIG.md` 与示例配置。**
   - 超出最小代码范围，但新错误码/审计/开关/双时钟需要操作者可见，否则“产品级”闭环不完整。

7. **告警审计使用 ASCII 标记，UI 使用中文文案。**
   - 审计 detail 延续现有 `key=value` 机器可读约定；中文“最后一次观察为 pending，当前上游状态未知”出现在卡片冻结文案。两者语义一致。

---

## 8. 风险与限制

- `approvals_observed_at_ms` / `last_observed_at_ms` 是进程内内存数据，随 job 1h GC/进程重启消失；审计行独立保存，不随 job GC 丢失。
- 告警只能证明“最后一次成功读取时 pending”，不能证明上游当前仍 pending；这正是文案使用“当前上游状态未知”的原因。
- `first_actionable_at_ms` 是“首次被控制台观察到可决策”的时间，不是上游生成审批的精确时刻；轮询间隔内可能晚 10s。
- 近似到期提醒阈值 300s 目前是前端常量；未新增服务端配置（避免扩大开关面）。
- 未做阶段 2–5 的跨连接核验，因此本阶段**不提供**超时后从控制台重新决策的能力；操作者仍应去成员原生 Muse 核对。
- 未在真实 staging/生产上游验证；所有结论限于代码与本仓库测试。

---

## 9. 提交记录

- 分支：`feature/approval-orphan-alert-p0`
- 基线：`be03ae9`（v1.18.4）
- 代码/测试/文档本地 commit：`4966bd7`（`feat(muse): close approval orphan alert loop and reject literal main`）
- 报告本身单独提交（`docs: add dsh xiaoa phase 1 report`），避免在代码 commit 中自引用哈希。
- 工作树：除既有调研报告与 `bin/` 等未跟踪文件外，代码与本报告均已提交；未 push / 未 merge / 未 tag。

---

## 10. 结论

P0 的“可观察时间 + 终态一次性告警 + 双截止时间 UI + 明确的未知态文案”闭环已完成；P2 的保留字 `main` 在服务端准入/线程读取与前端四个入口一致拒绝，并保留诊断审计，同时不丢失真实 side chat。阶段 2–5 与 D 按任务约束未做。
