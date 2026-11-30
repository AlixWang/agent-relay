# dsh xiaoa 阶段 1 修复报告：PR #41 Codex review（4 High / 4 Medium / 1 Low）

- 状态：**已完成（纯本地；未 push / 未 merge / 未 tag / 未部署）**
- 分支：`feature/approval-orphan-alert-p0`（在 `3c4dbb6` 之上追加修复 commit，未新建分支）
- 基线：`4966bd7`（阶段 1 代码）/ `3c4dbb6`（阶段 1 报告提交）
- 输入：`~/workspace/codex/xiaoa-phase1-pr41-review-2026-11-30.md`、`~/workspace/dsh-xiaoa-phase1-report-2026-11-30.md`
- 安全边界：全程纯本地仓库工作；未 SSH、未访问生产、未使用任何密码
- 交付 commit：见 §6（代码/测试/文档 + 本报告分别本地提交）

---

## 0. TL;DR

1. **9 项全部修复**：决定帧在途标记、异常 200 列表证据、relay 秒/毫秒倒计时、终态分类时刻固定 + 孤儿写库异步、赢家实际 outcome、观察时间保留与首次可决策顺序、分类器收窄（本轮候选 vs 同会话待核对 + 覆盖范围）、临近提醒与 toast/去重、模态框错误与旧链接顺序。
2. **新增/加强 11 个 Go 回归用例和 6 组 UI 断言**，其中 Codex 要求的 4 个“能在当前代码上暴露问题”的用例均已落地并通过：
   - 决定帧写出后与终态竞争（`TestDispatchedDecisionNotReportedAsOrphan`）
   - 异常 200 后旧卡与观察时间保留（`TestInvalidApproval200KeepsSnapshotAndObservation`）
   - 孤儿写库受阻时 lease 已释放、可开新聊天（`TestOrphanAuditDoesNotBlockLeaseRelease`）
   - 真实 UI tick 在两个不同截止时刻前后的显示（`_muse-approval-card.test.mjs`）
3. **验证全部通过**：`go vet ./...`、`go build ./...`、`go test ./...`、`make test-ui-js`；`go test -race ./internal/muse -count=1` 也通过（117.4s）。原 Codex 指出的 `TestTimeoutEmitsOrphanWarningOnce` 假时钟竞态已改为原子时钟。
4. **文档已统一**：`docs/MUSE-CHAT.md` 与 `docs/API.md` 对同一审计都写“精确 `round` 或 `session_single_pending`；弱同会话单列”；“不延迟 job 释放”已按 High 4 的实际异步行为改写。

---

## 1. 逐项修复说明

### High 1 — 已派发的决定被误报成孤儿

**问题**：`DecideApproval` 写出请求帧后释放 `job.mu`，2xx 后才把卡改成 `submitted`；timeout/cancel/replied 在此期间赢得终态时，分类器读到旧 `pending` 并告警。

**修复**（`internal/muse/chat_approvals.go`、`internal/muse/chat_probe.go`）：
- `ChatJob` 新增 `approvalDispatched map[string]bool`；`ChatApprovalView` 新增 `submission_dispatched`（JSON 可观测，UI 显示“决策已发出，等待上游结果（结果待确认）”，且按钮只读）。
- `probeDecideOnSessionNotify` 的释放钩子改为 `func(started bool)`：只有 transport 真正到达写帧时才传 `true`；校验失败、等锁超时等“从未写出”的路径传 `false`。
- `DecideApproval` 在该钩子里、**仍在 `job.mu` 内**调用 `markApprovalDispatchedLocked`，然后才 `Unlock`。因此终态竞争一旦在帧写出后发生，分类器看到 `SubmissionDispatched=true` 并排除该卡。
- `updateApprovalStateLocked` 在真正提交/失败/冲突等结果落定时清除在途标记，恢复“结果已确认/已失败”的语义。
- UI：在途卡不渲染首次/临近提醒、不可决策；冻结时显示“决策已发出，但结果未确认”，不再复用“上次观察 pending”的孤儿文案。

**回归用例**：`TestDispatchedDecisionNotReportedAsOrphan`。真实走 `DecideApproval`，transport 写出帧后阻塞响应；测试确认卡已带在途标记且只读，`CancelChat` 赢得终态后无 `muse.chat.approval_orphaned` 行。

### High 2 — 异常 200 会抹卡并推进观察时间

**问题**：`200 {"ok":false}`、`200 {}`、`pending:null` 被宽松解析器当成空列表，poller 发布空快照，删旧卡并刷新 `approvals_observed_at_ms`。

**修复**（`internal/muse/chat_approvals.go`）：
- `parseChatApprovals` 要求至少一个可识别的列表数组（`pending_approvals` 或 `pending`，且必须是 JSON 数组）；`[]` 合法，`null` 不算证据。
- 显式拒绝顶层 `ok:false`（即使带 `result`）。
- 无列表证据返回错误；`pollApprovals`/`refreshApprovalsForJob`/`DecideApproval` 现有错误路径因此不发布空快照、不推进观察时间；`DecideApproval` 返回 502 而不是把空列表当成功。

**回归用例**：`TestParseApprovalsRequiresListEvidence`（6 种坏 body 拒绝，3 种合法空列表接受）、`TestInvalidApproval200KeepsSnapshotAndObservation`（真实轮询连续收到 `ok:false`/`{}`/`pending:null` 后旧卡和观察时间不变）。

### High 3 — 倒计时单位错了

**问题**：`deadline_at` 是 Unix 秒，`museApprovalCountdown` 按毫秒；job 尚余 100 秒显示“已过期”。终态后 tick 依赖网络轮询，Muse 倒计时冻结。

**修复**（`internal/web/ui/js/muse.js`）：
- relay 截止显式 `relay * 1000` 传给 `museApprovalCountdown`；job 截止后仍显示“已停止等待”。
- 新增独立 1s 页面时钟 `startMuseChatClock` / `stopMuseChatClock`，在进入聊天路由时启动、离开时停止；tick 调用导出的 `patchMuseChatLiveText`，不再依赖 job 网络轮询，因此冻结卡的 Muse 到期倒计时继续走。
- `patchMuseChatLiveText` 同时负责按钮过期/忙状态禁用，避免两套 tick。

**回归用例**：`_muse-approval-card.test.mjs` 用两个**不同**截止（relay=1_900_000_100 秒，expiry=1_900_000_200_000 毫秒）实际执行 tick：t+50 显示 `50s` / `2 分钟`，t+90 显示 `10s` / `1 分钟`，t+110 relay 显示“已停止等待”而 expiry 继续显示 `1 分钟`；不是只断言 HTML 标签。

### High 4 — 孤儿审计挡在释放路径上

**问题**：孤儿 `AppendAudit` 同步写在 worker 的 `defer releaseChat/close(job.done)` 之前；库忙时成员不能开新聊天，且分类发生在终态审计后，等待写库期间卡可能过期导致零告警。

**修复**（`internal/muse/chat_jobs.go`、`internal/muse/chat_approvals.go`、`internal/muse/muse.go`）：
- `ChatJob.finish` 在赢得终态的同一把 `job.mu` 内调用 `captureApprovalOrphanLocked`，把候选、各类计数和 `nowMS` 固定下来。
- `auditOutcome` 仍同步写原终态审计（保持既有审计完整性），但孤儿审计改为 `queueApprovalOrphanAudit` 后台 goroutine；worker 的 `releaseChat` / `job.done` 不等待它。
- `maybeAuditApprovalOrphan` 优先使用已固定报告；只有测试/直接终态调用才回退到调用时分类（注释已写明）。
- 新增 `approvalOrphanAudits sync.WaitGroup` 供测试等待；生产路径不等待。

**回归用例**：`TestOrphanAuditDoesNotBlockLeaseRelease`。真实 worker 进入 timeout，`muse.chat.approval_orphaned` 的 `AppendAudit` 被阻塞；断言 `job.done` 已关闭、`chatLeaseActive=false`、同一成员可 `StartChat` 下一轮；随后把假时钟推进 1 小时再放行写库，审计仍写 `candidates=1 expired=0`，证明分类时刻固定在终态。

### Medium 5 — 告警里的 terminal 可能与 job 实际终态不同

**问题**：`finish` 按值接收 `out`；`stopChat` 先设 `Canceled` 时实际写入 `cancelled`，worker 却把原 `out` 传给 `auditOutcome`。

**修复**（`internal/muse/chat_jobs.go`）：`finish` 改为返回 `(chatOutcome, bool)`，返回真正提交的 outcome；`stopChat`、worker 的 cancel-requested 分支和正常分支全部用返回值审计/记录状态。

**回归用例**：`TestFinishReportsActualOutcome`（`Canceled=true` 时 `finish(timeout)` 返回并写入 `cancelled`，第二次 `finish` 被拒绝）。

### Medium 6 — 观察时间在决定路径丢失

**问题**：2xx 与派发时过期分支用 `rec.view` 整张替换缓存卡，`upsertApprovalViewLocked` 不保留 `last_observed_at_ms`/`first_actionable_at_ms`；且先按新 view 的 `Actionable` 写首次时间，再合并旧本地状态强制只读。

**修复**（`internal/muse/chat_approvals.go`）：
- `upsertApprovalViewLocked` 保留旧卡的两个时间字段（`FirstActionable` 取更早的单调值；`LastObserved` 在新值为 0 时保留）。
- `setApprovalsLocked` 改为：写入本次 `LastObservedAtMS` → 保留旧 `FirstActionable` → **先合并旧本地非 pending 状态并强制只读** → 最后才按最终 `Actionable && State==pending` 记录首次可决策时间。
- 在途标记同时保留。

**回归用例**：`TestApprovalDecisionKeepsObservationTimes`（2xx 后两个时间不变）、`TestSetApprovalsFirstActionableUsesFinalState`（旧 `unknown` 只读状态合并后不记录首次可决策；`upsert` 保留两个时间）。

### Medium 7 — 分类器收得不够严

**问题**：空 `Status`/`State` 可通过；`observedAtMS=0` 仍收候选；`session` 的 `message_mismatch`/`tool_call_mismatch`/窗外 `session_only` 都计入当前 job 的 `candidates`；100 张投影截断未说明。

**修复**（`internal/muse/chat_approvals.go`）：
- 分类器要求 `Status=="pending"` 且 `State=="pending"`；空/`unknown` 计入 `unknown` 并跳过。
- `observedAtMS<=0` 立即返回，候选与 review 均为空。
- 拆成两组：`Candidates` 只收精确 `round` 或 `AssociationReason==session_single_pending`；弱同会话卡进入 `SessionReview`，审计单列 `same_session_review` 和 `review_ids`。审计在只有 review 卡时仍会写（保留“去原生 Muse 核对”的价值），但不会把它们算作本轮候选。
- 新增 `dispatched`/`unknown` 计数；detail 记录 `scanned=N cap=100 coverage=complete|capped`，`capped` 明确表示已到投影上限、按 ID 排序靠后的卡可能未扫描。

**回归用例**：`TestOrphanClassifierRequiresExplicitPendingEvidence`（空状态/unknown 不计候选；3 张弱同会话进 review；gated session_single_pending 计候选；observed=0 零候选；审计 detail 分组正确）、`TestOrphanAuditReportsProjectionCoverage`（1 张 `coverage=complete`，100 张 `scanned=100 cap=100 coverage=capped candidates=100`）。

### Medium 8 — 临近到期提醒错误的卡，toast 去重只在一次路由停留内有效

**问题**：job 未冻结就给 `submitted`/`confirmed`/`unassociated` 卡渲染临近提示；首次可决策 toast 只看按钮存在，刚过期禁用的按钮也能通过；去重表每次进路由清空。

**修复**（`internal/web/ui/js/muse.js`）：
- 临近提示只在 `!frozen && state==='pending' && actionable && association∈{round,session} && !submission_dispatched` 时渲染。
- tick 先统一执行过期/忙禁用，再用 `buttons.some(b => !b.disabled)` 判定首次可决策 toast；已过期卡不会触发。
- `openMuseChatRoute` 改用 `resetMuseChatViewState()`，只清线程/job/忙/错误；`chatApprovalAnnounced` 与 `chatApprovalNearWarned` 跨路由停留保留，只有整页刷新才清空。

**回归用例**：`_muse-approval-card.test.mjs` 覆盖 submitted/unassociated/in-flight 不渲染临近提示；实际 tick 的临近 toast 只发一次；过期禁用按钮不触发“现在可决策”；`resetMuseChatViewState` 后去重表仍在、忙/错误被清。

### Low 9 — P2 手填报错在模态框背后，旧链接处理顺序与报告不符

**修复**（`internal/web/ui/index.html`、`internal/web/ui/js/muse.js`、`docs/MUSE-CHAT.md`）：
- `#mchatSettings` 内新增 `#mchatSettingsErr`；`switchChatSession(session, fromSettings)` 在设置对话框来源时把错误写到模态框内，页面 `#mchatErr` 不受影响；打开设置时清空模态框错误。
- 旧链接顺序改为代码实际保证的“**先显示保留字错误 → 再 `replaceState` 移除 `session=main` → 最后以空 session 读主线程**”：`openMuseChatRoute` 先设置状态并 `renderMuseChat()`，随后才改 hash。
- `docs/MUSE-CHAT.md` 同步写明该顺序与手填错误的显示位置。**选择改代码并同步文档**（不是只改文档）。

**回归用例**：`_muse-approval-card.test.mjs` 断言 index.html 存在 `#mchatSettingsErr`，手填 `main`/非法 ID 的错误写入模态框且不写 `#mchatErr`。

### 文档（实施报告 §7 偏差第 6 项）

- `docs/MUSE-CHAT.md`：统一为“精确 `round` 或 Option C `session_single_pending`”；弱同会话单列；补 `submission_dispatched`、覆盖范围、旧链接顺序；把“失败只记日志/计数，不延迟 job 释放”改写为“分类在终态固定，额外孤儿写库异步执行，不在 `releaseChat`/`job.done` 路径上”。
- `docs/API.md`：同一审计口径；job 快照补充 `submission_dispatched`、`scanned/cap/coverage`。
- `docs/CONFIG.md` 原开关说明语义未变，无需改动。

---

## 2. 新增/改动的回归用例与结果

### 2.1 Go（`internal/muse`）

| 用例 | 对应项 | 结果 |
|---|---|---|
| `TestParseApprovalsRequiresListEvidence` | High 2 | PASS |
| `TestInvalidApproval200KeepsSnapshotAndObservation` | High 2 | PASS |
| `TestDispatchedDecisionNotReportedAsOrphan` | High 1 | PASS |
| `TestOrphanAuditDoesNotBlockLeaseRelease` | High 4 | PASS |
| `TestFinishReportsActualOutcome` | Medium 5 | PASS |
| `TestApprovalDecisionKeepsObservationTimes` | Medium 6 | PASS |
| `TestSetApprovalsFirstActionableUsesFinalState` | Medium 6 | PASS |
| `TestOrphanClassifierRequiresExplicitPendingEvidence` | Medium 7 | PASS |
| `TestOrphanAuditReportsProjectionCoverage` | Medium 7 | PASS |
| `TestTimeoutEmitsOrphanWarningOnce`（改：原子时钟 + 指标等待） | 假时钟竞态 | PASS |
| `TestChatApprovalDecisionWriteDeadlineDistinguishesExpiryFromUnknown`（适配 `started bool` 钩子） | High 1 边界 | PASS |

### 2.2 JS（`make test-ui-js`）

`internal/web/ui/_muse-approval-card.test.mjs` 新增：
- 实际 tick 的双截止时间（两个不同 fixture 截止；relay 秒→毫秒；冻结后 expiry 继续走）。
- 临近提示资格（submitted/unassociated/in-flight 不渲染）。
- 首次 toast 只看可用按钮（过期禁用不触发）。
- 临近 toast 一次且在后续 tick 不重复。
- `resetMuseChatViewState` 跨路由保留去重表。
- `#mchatSettingsErr` 存在；手填 `main`/非法 ID 只写模态框。

结果：`make test-ui-js` 10 个 `_*.test.mjs` 全部通过。

---

## 3. 与 Codex 修复方向有偏差的地方及理由

1. **High 1 的在途标记只认“真正写出了帧”**：Codex 说“在释放同一把锁前记录已经开始提交”。`probeDecideOnSessionNotify` 的释放钩子也会在校验失败/等锁超时触发；若一律标记，会把从未发出的决策误标成在途并排除孤儿告警。因此把钩子签名改为 `func(started bool)`，只有 transport 实际写帧才标记。这比“释放即标记”更严格，符合原意。
2. **High 4 只把“额外孤儿写库”移出释放路径**：原终态审计（如 `muse.chat.timeout`）仍同步写，保持既有审计完整性和 fail-closed 语义；Codex 指的是新增孤儿审计挡路。分类在 `finish` 内固定，异步写只负责落库。
3. **Medium 7 选择“候选 + 同会话待核对”双列表，而不是把所有 `session` 一律收窄掉**：实施报告 §7 偏差 2 的理由（只读同会话卡仍值得去原生 Muse 核对）成立；因此 `SessionReview` 仍会写审计并给操作者提示，但不再冒充当前 job 的 `candidates`。审计在只有 review 卡时也会写，detail 明确 `same_session_review`/`review_ids`。
4. **High 2 额外拒绝顶层 `ok:false`**：Codex 的最低要求是“至少一个可识别列表数组”。同时拒绝 `ok:false` 更贴近失败语义（避免 `{"ok":false,"result":{"pending":[]}}` 这类失败信封被当成功空列表）。
5. **Low 9 选择改代码并同步文档**：让代码真正“先报错、再清 hash”，而不是把文档改成后报错；同时把顺序写进 `docs/MUSE-CHAT.md`，避免下一轮报告再对不上。
6. **Medium 7 的 100 张截断**：本次只“明确覆盖范围”（`coverage=complete|capped`），没有改投影排序/上限。把关联卡优先于未关联卡需要更大范围的投影策略变更，超出本次 review 修复。

---

## 4. 未做的事 / 残留限制

- **阶段 2–5 与 D（发送前拦截）未做**：连接租约修复、跨连接重新核验、原轮次证据 store、受控审批恢复写入口、未知提交确认均未做。
- **未改审批决策准入逻辑**：`DecideApproval` 的 waiting/代次/Option C/decision options/过期检查保持原样；只增加了“已写帧”标记。
- **未新增 schema/migration**：新字段仍是内存 job 快照。
- **未做真实上游/staging 契约验证**：纯本地单元/集成测试，未连接 Muse 生产。
- **High 2 的相反方向误报仍在**：`DecideApproval` 新鲜 GET 确认审批不在 pending 时返回 409，但旧轮询快照仍可能被终态告警使用。本次按要求修的是“异常 200 不发布空快照”；要彻底消除该窗口需要在 409 时发布“该卡已不在列表”的本地状态，涉及新的卡片状态/UI 语义，留待后续。
- **100 张投影靠后的关联卡仍可能被未关联卡挤出**：本次只让审计明确 `coverage=capped`，未改排序策略。
- **未 push / merge / tag / 部署 / SSH**。

---

## 5. 验证结果

环境：`~/sdk/go/bin/go`（go1.27.4 linux/amd64）、node v24.22.1。
沙盒 `~/.cache/go-build` 只读，使用仓库内 `GOCACHE=$PWD/.gocache GOMODCACHE=$PWD/.gomodcache`。

```text
== go vet ./... ==
VET_EXIT=0

== go build ./... ==
BUILD_EXIT=0

== go test ./... ==
ok  github.com/AlixWang/agent-relay/...（全部包通过，internal/muse 29.4s、gateway 13.8s、web 10.9s）
TEST_EXIT=0

== make test-ui-js ==
10 个 _*.test.mjs 全部通过（含 _muse-approval-card.test.mjs）
UI_EXIT=0

== go test -race ./internal/muse -count=1 ==
ok  github.com/AlixWang/agent-relay/internal/muse  116.316s
RACE_EXIT=0
```

修正说明：Codex 指出的 `TestTimeoutEmitsOrphanWarningOnce` 原实现直接写普通 `int64 env.clock`，与 worker 的 `Now` 读并发；本次改为 `atomic.Int64` 测试时钟（以及 High 4 用例使用独立原子时钟），race 套件在最终代码上通过。新用例没有引入新的数据竞争。

---

## 6. 提交记录

- 分支：`feature/approval-orphan-alert-p0`
- 修复代码/测试/文档 commit：`c654c1b`（`fix(muse): address PR #41 review findings`）
- 本报告单独提交（`docs: add dsh xiaoa phase 1 fix report`），不重复引用自身哈希
- 两个 commit 均在 `feature/approval-orphan-alert-p0` 上、位于 `3c4dbb6` 之后；不 push / 不 merge / 不 tag / 不部署
- 工作树：除原有未跟踪调研报告、`bin/` 与 `dsh-xiaoa-stuck-session-report-2026-11-29.md` 等既有文件外，本次改动均已提交。

---

## 7. 结论

Codex 的 4 High / 4 Medium / 1 Low 已全部按修复方向落地；四个能在原代码上暴露问题的回归用例已真实驱动生产路径并通过。文档与代码对孤儿审计的口径、以及“写库不挡释放”的行为已统一。剩余限制（409 方向的旧快照、100 张投影排序、阶段 2–5/D）已在 §4 明确列出。
