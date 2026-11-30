# dsh xiaoa phase 1 PR #41 第二轮修复报告（2026-11-30）

## 结论

- 第二轮 Codex review 唯一剩余发现（Medium：聊天路由异步进入泄漏 1 秒时钟 + 重复 patch 路径）已修复。
- 分支：`feature/approval-orphan-alert-p0`；基线 `c8a146b`；修复 commit：`a5df913`。
- 本地提交，未 push、未 merge、未打 tag、未部署、未访问生产。
- 四个门禁全部通过：`go vet ./...`、`go build ./...`、`go test ./...`、`make test-ui-js`。

## 修复说明

### 文件

- `internal/web/ui/js/muse.js`：生产修复。
- `internal/web/ui/_muse-chat-clock.test.mjs`：新增回归测试（真实驱动路由、异步恢复、interval、轮询渲染和双截止 fixture）。
- `internal/web/ui/_muse-state.test.mjs`：按“时钟是唯一 patch 入口”的新契约更新原有轮询测试。

### 关键逻辑

1. **路由代次 `chatRouteGen`**
   - `museState` 新增 `chatRouteGen`，`openMuseChatRoute()` 入口递增，`stopMuseChat()` 退出时递增。
   - `museChatRouteCurrent(routeGen)` 同时校验代次与 `currentRoute === 'muse-chat'`。
   - `openMuseChatRoute()` 在 `await refreshMuse()` 之后、`await loadMuseChatThread()` 之后（启动时钟前）校验；失效直接 return，不设置聊天状态、不渲染、不启动 timer。
   - `stopMuseChat()` 先递增代次再清 timer，保证“已经离开路由的异步恢复”无法再复活 interval。

2. **线程加载的在途取消**
   - `loadMuseChatThread()` 进入时同时捕获 `chatLoadToken` 和 `chatRouteGen`。
   - `await api(thread)` 的成功、异常、`finally` 三个恢复点都校验 token + 代次 + 路由；失配时不写 thread、不启动轮询、不渲染。
   - 这同时堵住了“离开路由后旧线程加载恢复并重新启动 job 轮询”的同类泄漏。

3. **单一 tick 入口**
   - 删除 `renderMuseChatMessages()` 对 `patchMuseChatLiveText()` 的直接调用；轮询渲染只负责数据/结构（innerHTML、签名、滚动）。
   - `startMuseChatClock(routeGen)` 现在是生产路径唯一调用 `patchMuseChatLiveText()` 的地方。
   - `startMuseChatClock` 保留“先停旧 timer 再起新 timer”的防护，并在创建 interval 前校验代次/路由；route 进入时立即 tick 一次，避免结构渲染后最多 1 秒空白。
   - interval 回调每次校验代次；失效时 `clearInterval` 并释放 `museState.chatClockTimer`，不会空转到下一次路由切换。

4. **启动顺序**
   - `openMuseChatRoute()` 在最终 `renderMuseChat()` 之后才 `startMuseChatClock(routeGen)`，使立即 tick 总是绘制最终结构；最后一次异步恢复点的代次校验就在启动时钟之前。

## 新增/更新回归用例

新增 `internal/web/ui/_muse-chat-clock.test.mjs`，用真实模块函数 + fake timer/DOM/fetch 驱动生产路径：

| # | 用例 | 断言与结果 |
|---|------|------------|
| 1 | `refreshMuse` 挂起期间离开路由 | 让 accounts 请求挂起，用真实 router `setRoute('muse')` 触发 leave handler `stopMuseChat`；恢复后存活 interval 为 0，旧入口未设置 `chatPeer`、未写聊天流、未 patch 文本。**通过** |
| 2 | 离开后再次进入 | 再次走真实 `onRoute('muse-chat')` enter handler；恰好 1 个 interval，初始倒计时 `100s`，下一 tick 变 `90s`；tick 不叠加 interval。**通过** |
| 3 | 代次失效的 interval 自清 | 捕获真实 interval 回调；代次失效后手动执行回调，interval 被清除、timer 槽归零、不再 patch；`startMuseChatClock(staleGen)` 拒绝启动。**通过** |
| 4 | 轮询渲染不直接 patch | 真实 `renderMuseChatMessages()` 写结构后，倒计时/审批卡查询次数为 0，占位文本仍为空；随后 `startMuseChatClock()` 才填充。**通过** |
| 5 | 时钟为唯一 tick 入口 | 时钟启动后 interval 数保持 1；倒计时随 tick 从 `50s` → `0s`。**通过** |
| 6 | 冻结卡双截止 | 复用上一轮 fixture：relay deadline 为 Unix 秒 `+100s`，Muse expiry 为 Unix 毫秒 `+200s`，job deadline `+100s`，在 `+50s` 启动。`+50s`：job/relay 均为 `50s`、Muse expiry `2 分钟`；`+110s`：relay `已停止等待`、Muse expiry `1 分钟`；冻结后结构渲染移除 job 倒计时，但下一 tick Muse expiry 继续走到 `50s`。**通过** |

原有 `_muse-approval-card.test.mjs` 的 tick/双截止/toast 用例保持通过；`_muse-state.test.mjs` 已改为“渲染只写结构、显式调用生产 patch 入口模拟时钟 tick”，继续覆盖“同 job 不重写 innerHTML、draft 原位更新”。

## 门禁结果

在仓库根目录执行：

- `GOCACHE=/tmp/dsh-go-cache ~/sdk/go/bin/go vet ./...` → 通过（无输出）
- `GOCACHE=/tmp/dsh-go-cache ~/sdk/go/bin/go build ./...` → 通过（无输出）
- `GOCACHE=/tmp/dsh-go-cache ~/sdk/go/bin/go test ./...` → 全部 `ok`（含 `internal/muse`、`internal/web` 等）
- `make test-ui-js` → 11 个测试文件全部通过，包含新增 `_muse-chat-clock.test.mjs`

说明：沙盒下默认 `GOCACHE=/home/hatch/.cache/go-build` 为只读，因此 Go 命令使用工作区外的可写临时缓存 `/tmp/dsh-go-cache`；Go 源码与测试本身未做任何缓存相关改动。

## 与 Codex 修复方向的偏差及理由

1. **额外硬化了线程加载后的轮询重启**：复审只点名 1 秒时钟，但 `loadMuseChatThread()` 同样可能在离开路由后恢复并重新启动 job 轮询。代次校验覆盖了该恢复点，属于同一类竞态的顺手封堵，未扩大功能范围。
2. **时钟改为在线程加载完成后启动**：原实现先启动时钟再 `await loadMuseChatThread()`。改为“最终渲染后启动并立即 tick”，既保留代次校验，又保证立即 tick 画的是最终结构，不会出现结构渲染把刚 patch 的占位符再清空。
3. **`startMuseChatClock` 增加可选 `routeGen` 参数与立即 tick**：生产调用显式传入入口捕获的代次；默认值仅用于兼容既有调用/测试。立即 tick 是“轮询不再 patch”后的必要补偿，不属于新增第二个 patch 入口。
4. **更新了原有 `_muse-state.test.mjs`**：该测试原先断言“轮询渲染路径填充倒计时”，与新的单一 tick 契约冲突；改为在渲染后显式调用生产 `patchMuseChatLiveText` 模拟时钟 tick，测试意图不变。

## 未做的事

- 未 push、未 merge、未打 tag、未部署。
- 未 SSH/VPS、未访问生产、未使用任何生产口令。
- 未修改 Go 生产代码；因此没有新增 Go 测试。
- 未改 `docs/MUSE-CHAT.md` / `docs/API.md`：本次只修正前端路由生命周期与 tick 所有权，文档中的协议/候选语义未变化。
- 未运行 `make test-ui-mobile`：不在本次要求门禁内，且需要 Playwright 浏览器安装；本次 UI 改动由 `make test-ui-js` 的行为测试覆盖。
- 仓库根目录既有的其他未跟踪报告/日志未纳入本次 commit。
