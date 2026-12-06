# 托管线程发现按 originator 过滤对齐（2026-12-06）

> 上游真值：`D:\qax\reagent\dev\git\codex` 的 `3ce8141ab3`，文件
> `codex-rs/tui/src/app_server_session/thread_list.rs`、`app/agents_overview_discovery.rs`、
> `task_mentions.rs`、`resume_picker.rs`、`lib.rs`。

## 1. 覆盖提交

| 提交 | 标题 | Go 落地位置 |
| --- | --- | --- |
| `fad661242b` (#65164) | Filter hosted TUI thread discovery by originator | `app/hosted_thread_discovery.go`、`app/remote_tui.go`、`app/agents_dashboard.go`、`app/agents_overview_tui.go`、`app/session.go` |

## 2. 已落地

托管 app-server 的线程列表会混入 Cloud 任务、CLI 会话与 GitHub code review，上游只让 TUI 发现
`codex_cloud` / `codex_work_cca` 两个 originator，其它连接保持不过滤。Go 侧按 Rust 的结构收口：

- `discoverThreads`（`app/hosted_thread_discovery.go`）：Rust `AppServerSession::discover_threads`
  的对应物 —— **赋值**而非合并 originator（上游同样是 `params.originators = ...`），再走
  `remoteThreadListWithCwdFallback` 保留 #43279 的旧 daemon 单 cwd 回退。
- 发现点统一经 `discoverThreads`：pinned 段（`agentsOverviewPinRequestOnClient`）、overview 分页
  （`remoteAgentsDashboardSource.listRecentThreadsForSourceKindsWithReadReceipts`）、命令中心搜索
  分页（`interactiveRemoteAgentsOverviewSearch`）、mention 搜索（`remoteTaskMentionSearchRunner`）、
  resume picker 分页与快照（`sessionPickerItemPageOnClient`、`interactiveRemoteSessionPickerItems`）、
  最近会话查找与 CLI picker 记录（`latestRemoteSession`、`remoteSessionRecordsByArchived`）。
- picker 分页加载抽出 `sessionPickerItemPageOnClient`：对应 Rust `load_app_server_page(&mut session, params)`，
  页面加载不再和「如何建立连接」耦合，因此可以像上游 `cloud_picker_pages_send_desktop_originators`
  一样用假会话验证每一页（含续页）带的 originator。
- 撤销上一轮在两处**超出上游范围**的应用：`named_session_lookup` 的上游仍是 `originators: None`
  （标签按本地匹配解析，不做发现过滤），已恢复不过滤；`remoteSessionRecordsByArchived` 保留过滤
  是因为它属于 picker 家族（Rust 走 `load_app_server_page`）。

## 3. 验证

- `go build ./...`、`go vet ./app/`、`gofmt -l app/hosted_thread_discovery.go app/hosted_thread_discovery_like_rust_test.go`
  干净。
- 新增 `app/hosted_thread_discovery_like_rust_test.go` 5 条：allowlist 值/空值语义与切片不共享、
  `discoverThreads` 覆盖调用方 originator（cloud）且远端连接线上参数不含该字段、pinned 段带过滤、
  hosted mention 请求只发一页并带过滤、picker 首包与续包都带过滤且 cursor 透传。
- `go test ./app/ -run 'HostedDiscoveryOriginators|DiscoverThreadsStamps|HostedPinnedSection|HostedTaskMentionSearch|HostedPickerPages' -count=1` 通过。
- `go test ./app/ -run 'Picker|TaskMention|AgentsOverview|LatestSession|RemoteSession|SessionPicker' -count=1`、
  `go test ./cloudbackend/ -count=1` 通过。
- `go test ./app/ -count=1` 仅 `TestDebugPromptInput` 失败，与本轮无关：`app/app_test.go` 与
  `prompt/skills_render.go` 在工作区**均未修改**，属 HEAD 上的过期断言（它期望 `- demo: Demo skill.`，
  而上游 Rust 自身也渲染 `- name: (file: <root>/<name>/SKILL.md)`，见
  `codex-rs/app-server/tests/suite/v2/compaction.rs:182`、`host_skills.rs:127`），待单独修断言。

## 4. 残差

无。上游本条 8 个文件全部对应到 Go 的发现路径；本地 app-server 拒绝 `originators`
（`ThreadListParams.Validate`）的既有约束未被绕过 —— 非 Cloud 连接线上参数不含该字段，用例已覆盖。
