# `BackendThreads` 状态收敛：#65340 判 not-applicable（2026-12-07）

上游：`2b282f5c` "Consolidate retained TUI conversation state in `BackendThreads` (#65340)"。
判 **not-applicable**：本提交是纯状态搬迁，没有行为增量；它新增的两条回归用例守护的都是更早的 Rust 行为，
而 Go 侧要么结构上不存在该通道（无从阻塞），要么整个特性（消息历史分页）尚未实现。

## 一、真值

- 规模：111 个文件、`+2494 / -1629`，几乎全是 `self.<field>` → `self.threads.<field>` 的路径改写。
- 新文件 `codex-rs/tui/src/app/backend_threads.rs` 只有 40 行，是一个字段清单（`thread_event_channels`、
  `thread_event_listener_tasks`、`side_threads`、`sidebars`、`pending_realtime_*_replay`、
  `temporary_structured_requests`、`pending_thread_titles`、`pending_app_server_requests`、
  `dynamic_tool_tasks`、`turn_tips` 等）。
- `agents_overview` 拆成 `OverviewThreads`（按线程的缓存元数据、未读、activity、`dispatched_requests`、
  `requested_permission_profiles`、`draft_cloud_environments`）与 `AgentsOverviewState`（workspace 选择与渲染状态）。
- 提交说明里的 "Testing" 只列两条回归用例：
  `enqueue_thread_event_does_not_block_when_channel_full` 与
  `active_history_batch_is_delivered_without_replay_buffering`（`app/tests/buffered_replay.rs`）。

## 二、为什么是「无行为增量」

- 逐行扫描本提交对 `codex-rs/tui/src/app/*.rs` 的新增行，剔除 `threads` / `overview` / `agent_navigation`
  路径片段后，剩余新增只有结构体字段声明与重排后的调用链，没有新的分支、判定或默认值。
- 两条用例守护的行为都早于本提交：
  - 「活跃历史批不进 replay buffer」的注释与实现来自 `7ed19a9758`（#33905）；
  - 「通道满时 `try_send` + spawn 投递」来自 `2af4f15479`（#18753）。
  即 `git log -S` 在 `2b282f5c^` 上已能定位到这两处，`#65340` 只是把它们搬进新容器并加锁。

## 三、Go 侧为何没有挂点

- Go 的 `ThreadEventStore`（`tui/app/thread_routing.go:23`）本身就是有界回放缓冲：`appendEvent`
  先 append 再从头裁剪到 `Capacity`，`EnqueueNotification`/`EnqueueRequest` 里没有任何 channel 发送，
  因此「入队不阻塞」在 Go 是构造性成立的，不存在 Rust 那条 `try_send` → `TrySendError::Full` → `tokio::spawn` 分支。
- Go 没有每线程 live 分发通道：`rg 'chan ServerEvent|ServerEventCh|threadEventListenerTasks'` 零命中，
  `NewThreadEventChannel` 除定义外无生产调用方；该 store 只被
  `tui/app/prompt_edit.go`、`tui/app/realtime_delegation.go`、`tui/app/session_lifecycle.go` 当作快照/回放模型使用。
  这正是 backlog §2 已登记的「每线程事件表」结构性残差，不是本提交造成的。
- agents overview 的按线程状态在 Go 落在 `tui/agents_overview` 的 `View`（如 `activity.go` 的
  `activity map[string]*AgentsOverviewActivity`、未读与预览），而不是 TUI app 的单一容器；容器形态不同，
  但被收敛的那些状态都有宿主。
- 第二条用例在 Go 无对应路径：`ThreadBufferedEventHistoryEntryResponse` 常量只被
  `ThreadEventSurvivesSessionRefresh` 及其用例引用，没有任何生产者；Go TUI 也没有消息历史分页
  （无 `AppEvent::LookupMessageHistoryBatch` / `request_older_history_page` 的对应物）。
  该缺口属 backlog §2 的分页残差（含 `#61919` 的 per-pane 去重），不由本提交引入。

## 四、本轮产出

- 新增 `tui/app/thread_event_enqueue_like_rust_test.go`：`capacity = 1` 的 store 上连续入队两条通知，
  断言调用在期限内返回（Go 的「不阻塞」替代证明），缓冲长度守住 `Capacity`，且溢出后保留的是**最新**一条
  （`Snapshot()` 只剩 `warning`）。这钉住的是 Go 侧等价不变量：有界回放淘汰最旧、永不阻塞。
- 反向验证：把 `appendEvent` 改成「满则丢弃新事件」后该用例即红（快照里留下的是 `thread_closed`），
  说明用例对溢出策略有牙齿。

## 五、重判触发条件

- Go 若引入每线程 live 分发通道（带容量、可能满），必须连带移植 `try_send` 满时 spawn 投递的规则与
  `enqueue_thread_event_does_not_block_when_channel_full` 的语义。
- Go 若实现消息历史分页（或把 `tui/app` 的回放缓冲接进分页路径），必须移植
  「活跃线程的 `Batch` 响应直接投递、不入 replay buffer；非活跃线程入 buffer」这条规则，
  并同时处理 `#61919` 的 per-pane 渲染去重。
