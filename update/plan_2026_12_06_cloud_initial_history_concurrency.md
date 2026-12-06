# Cloud 首屏历史并发加载对齐（2026-12-06）

> 上游真值：`D:\qax\reagent\dev\git\codex` 的 `3ce8141ab3`，文件
> `codex-rs/app-server-client/src/cloud.rs`、`cloud_backend/requests.rs`、
> `codex-rs/tui/src/app_server_session/history.rs`。

## 1. 覆盖提交

| 提交 | 标题 | Go 落地位置 |
| --- | --- | --- |
| `53052950cb` (#65364) | Load initial Cloud history concurrently when switching threads | `cloudbackend/prepared.go`、`cloudbackend/requests.go`、`app/remote_tui_cloud.go` |

## 2. 已落地

切到 Cloud 任务时，首屏 item 页原先要等 turn 元数据页读完：两者都在同一个串行 worker 里排队，
哪怕它们彼此独立。

- `cloudbackend/prepared.go`：
  - `PreparedResume` 增加 `ended` 通道（`endOnce` 保证只关一次），在 `commitPreparedResume`
    成功、`discardPrepared`、以及 scope 被替换时关闭 —— 对应 Rust
    `CloudRequestHandle::prepared_turns` 里「scope 退休即取消直连读」的语义。
  - `PreparedResume.Request` 把 `thread/turns/list` 分流到新增的 `turnsList`：
    仍然校验只读本会话（`preparedHistoryTargets`），但读取走 `listTurnsDirect` 而不再排队；
    同时 `select` 在 `ended` / client `done` / `ctx` 上，scope 一退休就返回
    `Prepared Cloud resume ended.`（Rust `PreparedResumeEnded`）。
  - item 页仍旧走 worker，因此 partial-history 警告的记账仍留在单线程派发侧，与 Rust
    「item 页拥有 partial-history warning」一致。
- `cloudbackend/requests.go`：`listTurns` 拆成「解析参数 / 取页 / 转协议」三段，新增
  `listTurnsDirect` —— 只调用 `source.ListTurns` 与转换，不触碰派发 goroutine 的
  attachment、恢复态与 `warningSink`，可安全并行。
- `app/remote_tui_cloud.go`：`remoteTUILoadCloudInitialHistory` 先把首屏 item 页丢进
  goroutine，同时在本 goroutine 读 turn 元数据页，两者都拿到后再组装（对应 Rust
  `join_initial_pages`）。错误优先级与 Rust 一致：item 页失败优先上报，避免把「scope 退休
  导致的取消」当成根因；后续分页与「item 指向更老 turn 时补拉 turn」仍按原顺序进行。

## 3. 残差与注意事项

- Rust 用 `tokio::try_join!` + `PreparedResumeEnded` 特判来保证「item 错误先于取消」；
  Go 侧因为两路都等待完成、且显式先检查 item 错误，得到同样结果，没有引入额外的错误类型判断。
- Go 没有 Rust 的 `HISTORY_ITEM_SCAN_LIMIT` 行数预算，首屏预算仍是
  `remoteTUICloudInitialHistoryTurns=5` / `remoteTUICloudHistoryItemPageLimit=100`，
  本轮不改预算，只改读取时序。
- 直连读依赖 `cloudSource.ListTurns` 可并发调用（HTTP 客户端）；`waitWhileListening`
  这类服务恢复事件循环的路径没有进入直连分支，避免跨 goroutine 改派发态。

## 4. 验证

- 新增 `cloudbackend/prepared_turns_concurrent_like_rust_test.go`：
  item 页占住 worker 时 turn 元数据仍能读出；commit 后 turn 读返回
  `Prepared Cloud resume ended.`；scope 被 `Discard` 时仍在飞行中的 turn 读立即结束。
  （其中「占住 worker」用例已做反向验证：把 turns 读改回 worker 排队会 5s 超时失败。）
- 新增 `app/cloud_initial_history_concurrent_like_rust_test.go`：
  首屏两读重叠（串行化会死锁超时，已做反向验证）；turn 与 item 同时失败时上报 item 错误。
- 绿：`go test ./cloudbackend ./app -run "Cloud|Prepared"`、`go test -race` 上述用例、
  `go test ./parity`。
