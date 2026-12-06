# #65410 TUI 运行时覆盖按 backend 隔离（2026-12-06）

Rust 提交：`c4c02a3b` Keep TUI runtime overrides scoped to each backend (#65410)

## 1. 上游语义（逐字取自真值仓库）

真值来源：`git show c4c02a3`（仓库 `D:/qax/reagent/dev/.codex-rs-ref`，见第 5 节）。

- 每个 backend 连接持有 `RuntimeOverrides { cwd, approval_policy, approvals_reviewer,
  permission_profile }`；`InitialBackendSessions` 用 `RuntimeOverrides::default()` 播种。
- 启动/恢复时用**目的地**的覆盖构造 `BackendSettings { target, config, local_settings, runtime }`。
- 只有在切换成功后 `self.adopt_runtime_overrides(settings.runtime)`。
- 与服务端回报冲突的已保存覆盖要丢弃（`explicit_permissions` 比较与 resume 权限合并），
  已确认的具名 profile 按恢复目录刷新权限。

## 2. Go 侧落点

Go 的 TUI 同时只持有一条连接（`backend_switch.go` 顶部注释已说明），因此覆盖按 backend 存在
模型上，而不是连接上。

新增 `tui/tea/backend_runtime_overrides.go`
- `backendRuntimeOverrides`：CWD / ApprovalPolicy / ApprovalsReviewer / PermissionProfile。
- `runtimeOverridesSnapshot()`：从 `sessionCWD`、`State.ApprovalPolicy`、`State.ApprovalsReviewer`、
  `State.Sandbox`（经 `normalizePermissionProfileID`）读当前值。
- `runtimeOverridesFor(id)`：已访问过的 backend 返回其记录，否则返回启动基线
  （`baselineOverrides`，对应 Rust 的 `RuntimeOverrides::default()` 播种）。
- `saveRuntimeOverrides(id)`：离开一个 backend 时落账。
- `adoptRuntimeOverrides(overrides, before)`：切换成功后安装目的地覆盖；**恢复过程已经给出值的
  字段不覆盖**，这正是 Rust「丢弃冲突覆盖」的落地。
- `destinationResumeCWD(id)`：跨 backend 用目的地的 `/cd`，同 backend 仍用当前显示目录。

接线
- `resume_cwd.go`：新增 `resolveResumeSelectionCWDFrom(selection, currentDirectory)`，
  原函数按 `m.sessionCWD` 委派，行为不变。
- `backend_switch.go`：`applyBackendSwitchSelection` 用
  `resolveResumeSelectionCWDFrom(selection, m.destinationResumeCWD(owner))`；
  `applyBackendSwitchResult` 在恢复前 `saveRuntimeOverrides(outgoing)` 并快照，
  恢复后 `adoptRuntimeOverrides(destination, beforeResume)`，再把目的地记录同步为实际运行值。
  失败分支在恢复之前返回，因此覆盖不会被采纳。

## 3. 与上游的差异

- Rust 的 `RuntimeOverrides` 还参与新的 resume 权限合并与具名 profile 权限刷新
  （`config_persistence.rs` 里的 `resume_permissions`）。Go 的 resume 权限来自
  `ThreadSettings` 与 `ResumePermissions` 既有路径，本次未改那条链路，只做「按 backend 存/取/采纳」。
- Rust 改动面 26 文件，其中 `backend_selection.rs` 同时改 start 与 resume 两条准备路径；
  Go 的 start 路径（新开会话）不经过 `BackendSwitchRequest`，本次未涉。

## 4. 验证

- `go build ./...`、`gofmt -l` 干净；`go test ./tui/tea/ -run BackendSwitch -count=1` 通过。
- 新增 `tui/tea/backend_runtime_overrides_like_rust_test.go`：
  1) 跨 backend 恢复用目的地的 `/cd`（`/source-cd` 不外溢），同 backend 仍用当前目录；
  2) 切换失败时 CWD／审批策略／backend 归属保持不变；
  3) 成功后采纳目的地的 policy/reviewer/profile，源 backend 记录 `/source-cd`+`on-request`+`user` 供回程；
  4) 恢复自带的目录胜出，冲突的保存覆盖被丢弃。

## 5. 真值仓库（本回合新增，后续各项都用它）

`D:/qax/reagent/dev/.codex-rs-ref`：`git clone --filter=tree:0 --single-branch --branch main
--no-checkout https://github.com/openai/codex.git`，14746 个提交，`git log -1` 为
`4a7cc49 2026-12-06 Make the settings update example task-specific (#65982)`。
`git log --grep="#65xxx"` 可直接定位任意待办提交，`git show <sha>` 按需取回补丁。
此前「无真值、按行为面实现」的限制由此解除，后续项应逐字对照。
