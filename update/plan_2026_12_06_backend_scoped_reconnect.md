# 重连恢复范围收窄对齐（2026-12-06）

> 上游真值：`D:\qax\reagent\dev\git\codex` 的 `3ce8141ab3`，文件
> `codex-rs/tui/src/app/reconnect.rs`、`app/backend_selection.rs`、
> `app/dynamic_tool_tasks.rs`、`app/user_verification.rs`、`app/event_dispatch.rs`。

## 1. 覆盖提交

| 提交 | 标题 | Go 落地位置 |
| --- | --- | --- |
| `ed3ccd4c21` (#65154) | Scope TUI reconnect recovery to the affected backend | `tui/tea/backend_switch.go`、`tui/tea/thread_approvals_reconnect.go` |

## 2. 已落地

改动前 Go 的断线处理是「一遍扫平」：`dropStaleBackendRequests` 把**所有**停放请求清空，
`retireThreadApprovalsForReconnect` 把**所有**排队审批清空。多连接宿主下，显示中的 backend 断线
会连带丢掉其他仍连接 backend 的待办（Rust #65154 的原始症状）。

- `tui/tea/backend_switch.go`：
  - `dropStaleBackendRequests(backendID)`：只退掉与该连接同 backend 的停放请求
    （对应 Rust `pending_app_server_requests.retain_threads(|id| owner(id) != reconnecting)`）。
    切换时因已有弹窗而再次停放的条目会带显示中 backend 的戳，这些才属于死掉的连接。
  - `voiceCallActive()`：`VoiceConversation.Running() && ThreadID != ""`（Rust
    `voice_owner_thread_id` 要求有 thread id）；`applyBackendSwitchSelection` 在
    `rejectPendingPermissionRootSwitch` 之后、活跃轮检查之前拒绝切换，文案逐字一致：
    `End the voice call before switching.`
- `tui/tea/thread_approvals_reconnect.go`：`retireThreadApprovalsForReconnect` 按
  `threadBackendOwner` 收窄 —— 属于其他 backend 的排队审批保留、不进 replay 列表；
  审批弹窗只在它属于重连 backend 时关闭并保留既有 info 文案。

## 3. 已知残差（本条判 partial 的原因）

| 残差 | Rust | Go |
| --- | --- | --- |
| 连接代际信封 | `AppEvent::BackendCompletion{backend_id, generation}` + `backend_event_generations` + `for_connection`/`accept_backend_completion`，退役连接完成的结果直接丢弃 | host→TUI 的消息没有代际戳（`AppServerDisconnectMsg{}` 也不带 backend）；要落地须给 dynamic tools / recap / thread title / verification / sidebar openings 全链路加代际 |
| user verification 生命周期 | `prompt_cancelled` token、`UserVerificationFinished{backend_id}`、非显示线程走 `try_resolve_app_server_request`、完成后关闭提示 | 只有提示渲染（`tui/tea/elicitation.go`），没有签名/验证 RPC 流程，没有可接的完成事件 |
| 后台 backend 的请求解析 | 落到 pending prompts 与 agents overview（`app_server_requests.rs`、`thread_routing.rs`） | 已有 `dropBackendRequest`（ServerRequestResolved 清理停放项），overview 一侧未接 |
| 每线程事件表 | `thread_event_channels` 逐个替换、`temporary_structured_requests`/`pending_thread_titles`/`agents_overview.dispatched_requests` 按 owner 保留 | Go 无这些表（`thread_approvals_reconnect.go` 头注释已记录该结构差异） |
| 侧栏文档打开 | `OpenModelSidebarDocument` 走 scoped `try_send`（`open_in_codex.rs`） | 无对应 scoped 发送路径 |
| 跨 backend 新建会话的语音守卫 | `switch_to_new_backend_session` 与 `can_choose_new_backend` 同样拒绝语音通话中新建 | Go 模型没有跨 backend 新建会话的入口（只有 `NewSessionStartFailedMsg` 失败上报），本轮只守 resume 路径 |
| resolve 失败上报 | 只在显示线程时 `add_error_message`，否则 `tracing::warn` | Go 无该错误文案，无处收窄 |

## 4. 验证

| 命令 | 结果 |
| --- | --- |
| `go build ./...` | 通过 |
| `go vet ./tui/tea/` | 通过 |
| `go test ./tui/tea/ -run 'TestReconnectKeeps|TestReconnectWithout|TestCrossBackendSwitchRequires' -count=1` | 通过（4 条：其他 backend 的停放请求保留、其他 backend 的排队审批保留且不 replay、无其他 backend 时照旧清空、语音通话阻止跨 backend 切换且结束后可继续） |
| `go test ./tui/tea/ -count=1` | 通过（连续 3 次） |

观察：其中一次全包运行出现过一例渲染类失败（详情视图含 `Show less` / `enter collapse` 的片段），
随后 3 次全包与 8 次单测（`-run TestTranscriptActivityFocus`）均通过，未发现与本轮改动的关联，
按既有 flake 记待观察。
