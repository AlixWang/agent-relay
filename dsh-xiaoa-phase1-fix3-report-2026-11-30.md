# dsh xiaoa phase 1 PR #41 第三轮修复报告（2026-11-30）

## 结论

- 第三轮 Codex review（NEEDS CHANGES）剩余的 2 Medium + 2 Low 均已修复，四项都是上一轮修复留下的边角。
- 分支：`feature/approval-orphan-alert-p0`；基线 `e7e5959`；修复 commit：`da770e1`
  （仅改 `internal/web/ui/js/muse.js` 与 `internal/web/ui/_muse-chat-clock.test.mjs`）。
- 四个门禁全部通过：`go vet ./...`、`go build ./...`、`go test ./...`、`make test-ui-js`。
- 本地提交，未 push、未 merge、未打 tag、未部署、未访问生产、未使用任何生产口令。

## 修复计划（实施前写入）

第三轮 Codex review 判定：原 Medium 的 interval 泄漏与单入口已确认修好；剩余 2 Medium + 2 Low：

| 级别 | 问题 | 修复方向 |
|---|---|---|
| Medium | 代次检查晚于账号状态写入 | 把有效性检查传入 `refreshMuse()`，成功/异常分支在写状态、渲染、动 timer 前检查 |
| Medium | 结构重绘清空实时文本 | 重建 DOM 后、浏览器绘制前请求同一个时钟 tick（与时钟共用入口） |
| Low | 旧线程请求的 `finally` 仍写 `chatLoading` | 退出/新入口重置 loading，`finally` 的写入与渲染受 `stillCurrent()` 保护 |
| Low | 拒绝旧代次启动时先停掉有效时钟 | 代次检查前移到 `stopMuseChatClock()` 之前；可选移除 `routeGen` 默认值 |

计划新增 6 个回归用例（见下表）。骨架先写入本文件，实施过程中逐项补齐。

## 修复说明（文件 + 关键逻辑）

### Medium 1 — 代次检查晚于账号状态写入

文件：`internal/web/ui/js/muse.js`

- `refreshMuse(opts)`（约 456 行）新增可选 `{ stillCurrent }` 谓词。
  - 成功分支：`await api(MUSE_ACCOUNTS)` 返回后**第一件事**就是检查；失效直接
    `return false`，之后的 `accounts / facets / status / chatStatus / loaded / error`
    写入、`renderMuse()`、`startMuseTimer()` 全部不执行。
  - 异常分支：进入 `catch` 后先检查；失效直接返回，不写 `museState.error`、不渲染、
    也不执行 401 分支的 `stopMuseTimer()`。
  - 该谓词是可选参数，其余约十个调用点（Muse 页 15s 自动刷新、保活/唤醒后的刷新、
    授权对话框回调等）不传，行为与之前完全一致。
- `openMuseChatRoute()`（约 1712 行）在入口捕获 `routeGen` 后，以
  `refreshMuse({ stillCurrent: () => museChatRouteCurrent(routeGen) })` 传入本次入口的
  有效性检查。await 之后原有的 `museChatRouteCurrent(routeGen)` 检查保留，作为第二道
  保险，但真正防止覆盖的是刷新内部的检查。
- 这样旧响应在**写任何状态之前**被丢弃；不会出现“新入口已选中 alice 并启动时钟，旧响应
  把账号列表改回 `[]`、部署状态改回关闭”。

### Medium 2 — 结构重绘清空实时文本

文件：`internal/web/ui/js/muse.js`

采用 Codex 给出的**方案 A**（结构变更在浏览器绘制前请求同一个时钟 tick）：

- `startMuseChatClock()`（约 1279 行）把内部 `tick` 闭包登记到模块级 `chatLiveTick`
  （约 1256 行）；`stopMuseChatClock()` 与代次失效的自清逻辑都会注销它。
- 新增 `requestMuseChatLiveTick()`（约 1260 行）：只调用正在运行的时钟 tick。
- `renderMuseChatMessages()`（约 1534 行）在 `stream.innerHTML = museChatJobsHTML(...)`
  之后**同步**调用 `requestMuseChatLiveTick()`，再设置 `scrollTop`。重建出来的倒计时、
  草稿、审批卡节点在本帧绘制前就被同一 tick 填好，不会出现约 1 秒的空白。
- `patchMuseChatLiveText()` 的生产调用点仍然只有时钟 tick 一处（`grep` 可证：
  唯一调用在 1290 行），没有第二条 patch 代码路径；`now` 也仍然只有时钟一个来源。
- 提前 tick 会一并处理草稿文本与审批双截止（relay 秒 / Muse 毫秒），不只是倒计时。

**选方案 A 而不选方案 B 的理由**：方案 B 要在重建时把上一份实时文本带进新节点，等于
另存一份 countdown/draft/approval 文本快照并复制 patch 逻辑；一旦 job 冻结、节点集合
变化（例如倒计时节点消失），旧文本可能被带进本应重新计算的新节点。方案 A 始终从
当前 jobs 重新计算，只有一个 `now` 来源，也不新增“第二条 patch 路径”。

### Low 1 — 旧线程请求的 `finally` 仍写 `chatLoading`

文件：`internal/web/ui/js/muse.js`

- `stopMuseChat()`（约 1992 行）：递增代次后重置 `museState.chatLoading = false`，
  离开路由立即释放面板 loading，不再等旧响应。
- `openMuseChatRoute()` 入口同样把 `chatLoading` 重置为 false（上一入口的在途线程加载
  不再拥有该标志）。
- `loadMuseChatThread()` 的 `finally` 从“只校验 token”改为整体受
  `stillCurrent()`（token + 代次 + 当前路由）保护：失效时既不写 `chatLoading`，
  也不渲染。有效响应路径行为不变。

### Low 2 — 拒绝旧代次启动时会先停掉有效时钟

文件：`internal/web/ui/js/muse.js`

- `startMuseChatClock(routeGen)`（约 1279 行）把 `museChatRouteCurrent(routeGen)` 检查
  移到 `stopMuseChatClock()` **之前**：旧代次调用直接返回，新时钟的 interval、
  `museState.chatClockTimer` 槽位与 `chatLiveTick` 都不受影响。
- 移除 `routeGen` 默认值（Codex 的可选建议），要求今后的异步调用显式声明自己属于哪次
  入口。生产调用点只有 `openMuseChatRoute()` 一处，已显式传入捕获的代次；测试里的
  三处调用也全部改为显式传参（无参调用现在 fail-closed：不启动、也不误停）。

## 新增回归用例清单与结果

文件：`internal/web/ui/_muse-chat-clock.test.mjs`（69 个断言，9 个场景）。关键改动是
**桩 DOM 在每次 `innerHTML` 赋值时按新 markup 重建倒计时/草稿/审批卡节点**，因此测试
只能读到真正在屏幕上的新节点，不可能再复用已脱离的旧节点。

| # | 场景 | 断言 | 结果 |
|---|------|------|------|
| 1 | `refreshMuse` 挂起期间离开路由（上一轮用例保留） | 无 interval、旧入口不设 peer、不写聊天流、不 patch | 通过 |
| 2 | **Medium 1**：两个入口的 accounts 请求同时在途，新响应先完成、旧响应后完成 | 旧响应返回后 `accounts` 仍为 `[alice]`、`chatStatus.deploy_enabled` 仍为 true、`muse table` 未被重绘为空、聊天流写入次数不变 | 通过 |
| 2b | **Medium 1 异常分支**：旧请求 500 晚到 | `museState.error` 保持空、新 accounts 保留、表格未被错误态重绘 | 通过 |
| 3 | 重新进入路由（上一轮用例保留） | 恰好 1 个 interval、初始 `100s`、下一 tick `90s` | 通过 |
| 4 | **Low 2**：新时钟存活时用 stale 代次调用 `startMuseChatClock(staleGen)` | interval 仍在、`chatClockTimer` 槽位 id 不变、下一次 tick 仍把 `100s` 更新为 `90s`、interval 数仍为 1 | 通过 |
| 5 | 代次失效的 interval 自清（上一轮用例保留） | 回调清除自己的 interval、槽位归零、不再 patch；无存活时钟时 stale start 不启动 | 通过 |
| 6 | **Medium 2**：真实 `renderMuseChatMessages()` 结构重绘（首次草稿），重绘后**不执行 interval** 直接读新节点 | 新倒计时节点 `100s`（非空）、新草稿节点 `first draft`、新审批卡 relay `1 分钟`、Muse 到期 `3 分钟`；随后 interval 仍能走到 `50s / 已停止等待 / 1 分钟 / 0s` | 通过 |
| 6b | **Medium 2 冻结**：job 变 timeout，结构重绘后立即读**新卡节点** | 新卡对象与重绘前不是同一对象；新 `data-approval-expires` 节点立即为 `1 分钟`（非空）、relay 立即为 `已停止等待`、新草稿节点仍有文本；旧倒计时节点保持 `0s` 且新结构已无倒计时；下一 tick 继续到 `50s` | 通过 |
| 7 | **Low 1**：线程请求挂起时真实 router 退出路由 | 退出后 `chatLoading === false`；旧响应返回后仍为 false、不写线程、不渲染、不重启轮询、无 interval | 通过 |

### 反向验证（证明用例真的能抓住回归）

对生产代码逐项做临时 mutation，运行同一用例，确认对应断言失败；每次 mutation 后都恢复
代码并重跑全绿：

| mutation | 结果 |
|---|---|
| 删除 `refreshMuse` 成功分支内部检查（恢复成“返回后再查”） | FAIL：`the stale accounts response did not clear the newer account list` |
| 删除结构重绘后的 `requestMuseChatLiveTick()` | FAIL：`a structural re-render repainted the NEW job countdown before the next interval` |
| `finally` 恢复 token-only 且移除 `stopMuseChat` 的 loading 重置 | FAIL：`leaving the route reset the loading flag` |
| `startMuseChatClock` 恢复“先 stop 再查代次” | FAIL：`a stale start left the live timer slot untouched` |

## 门禁结果

在仓库根目录执行（Go 使用工作区内可写的 `GOCACHE=$PWD/.gocache`，源码与测试不受影响）：

- `~/sdk/go/bin/go vet ./...` → 通过（无输出）
- `~/sdk/go/bin/go build ./...` → 通过（无输出）
- `~/sdk/go/bin/go test ./...` → 全部 `ok`（含 `internal/muse`、`internal/web` 等，无 FAIL）
- `make test-ui-js` → 11 个测试文件全部通过，包含
  `_muse-chat-clock.test.mjs`（本次新增/改写）、`_muse-state.test.mjs`、
  `_muse-approval-card.test.mjs`

说明：本轮没有改动 Go 生产代码；门禁是对整仓回归的确认。

## 与 Codex 修复方向有偏差的地方及理由

1. **Medium 2 选择方案 A（请求同一时钟 tick），未选方案 B（重建时保留实时文本）**：
   理由见上——只有一个 `now` 来源、不复制 patch 逻辑、不会把旧文本带进已冻结/已变化
   的新节点。实现上 `renderMuseChatMessages()` 调用的是时钟自己登记的 tick 闭包，
   没有第二处调用 `patchMuseChatLiveText()`。
2. **Medium 1 用 `{ stillCurrent }` 选项对象而不是位置参数传代次**：这样约十个非路由
   调用点完全不改，且复用了同一个 `museChatRouteCurrent()` 规则（代次 + 当前路由）；
   检查发生在 `refreshMuse` 内部，位置与 Codex 要求一致。
3. **Low 1 同时实现了“退出/新入口重置”和 `stillCurrent()` 守卫，而不是二选一**：
   退出重置让 spinner 立即消失；入口重置覆盖“新入口不会走 `loadMuseChatThread`”的
   情况；`finally` 守卫才是真正堵住旧响应改写状态的竞态修复。三者互补，不冲突。
4. **Low 2 采纳可选建议，移除 `routeGen` 默认值**：生产仅一处调用，测试三处调用全部
   改为显式传参。无参调用现在 fail-closed（不启动也不误停），避免今后异步调用借用
   默认值绕过代次检查。
5. **测试桩 DOM 改为每次 `innerHTML` 重建节点**：这是对 Codex 指出的“旧节点复用导致
   测试盲点”的直接修正；如果不改桩 DOM，Medium 2 的回归断言仍会读到已脱离的节点。
6. **额外覆盖了 `refreshMuse` 异常分支与“新节点身份”断言**：review 只要求成功后覆盖
   场景，但同一竞态在 `catch` 里同样会写 `museState.error` 并渲染，属于同一修复点；
   冻结用例显式断言新卡对象 `!==` 旧对象、旧倒计时节点保持旧值。

## 未做的事

- 未 push、未 merge、未打 tag、未部署。
- 未 SSH/VPS、未访问生产、未使用任何生产口令。
- 未修改 Go 生产代码，因此没有新增 Go 测试。
- 未改 `docs/MUSE-CHAT.md` / `docs/API.md`：本次只修前端路由生命周期、实时文本所有权
  与 loading 状态，协议与候选语义未变。
- 未运行 `make test-ui-mobile`：不在本次要求门禁内，且需要 Playwright 浏览器；本次
  UI 改动由 `make test-ui-js` 的行为测试覆盖。
- 仓库根目录既有的其他未跟踪报告/日志未纳入本次 commit。
