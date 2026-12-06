# Rust #65325：Guardian 根上下文识别 host 选定的 handoff（2026-12-07）

上游：`ea5f6b30` "Recognize host-selected MCP handoffs in Guardian context (#65325)"，Go 落点 `appserver` 的根上下文证据。

## 一、真值与对照结论

Rust 侧（快照）分两层：

- `core/src/agent/control/root_handoff.rs`：扫描历史里的 `FunctionCall`（namespace 必须是 `collaboration`、配置的 tool namespace、`functions` 或缺省）与嵌套 `executed_tool_calls`，把 `spawn_agent`（`task_name`）/`send_message`、`followup_task`（`target`）解析成 recipient，并连同「前一条用户输入的接收顺序」记为 `RootHandoff{recipient, boundary}`；`handoff_boundaries` 再筛出 worker 自身或其后代边界。
- `guardian-context/src/preparation/root.rs::select_root_handoff_indices`：每个边界取前 3 条有序消息，另外始终保留最新 3 条有序消息，并保留全部用户输入与无序 legacy 证据。

Go 早已落地同构实现（此前账本按符号名 `mcpHandoff` 误判为「仍缺」）：

- `appserver/guardian_root_handoff.go`：`guardianRootHandoffBoundaries`（直接调用 + `executed_tool_calls` 嵌套调用；`guardianRootItemOrder` 只认未继承的 `user_input_order`）、`guardianRootHandoffArguments`（`spawn_agent`→`task_name`，`send_message`/`followup_task`→`target`，canonical 路径解析后要求非根、且是 worker 自身或祖先）、`guardianRootHandoffSelection`。
- `appserver/guardian_root_context.go::guardianSelectRootHandoffIndices`：窗口 3、最新 3、全部用户输入与无序证据，与 Rust 逐条一致。
- 开关：`features.guardian_root_handoff_context`（`agent_runtime.go`），对应 Rust 的 `include_handoffs`。

## 二、本次补做

唯一确定差距：Rust 在扫描直接调用前有 namespace 门控——只有 `collaboration`、配置的 tool namespace、`functions` 或缺省命名空间才算 handoff；Go 原先只看工具名，因此某个 MCP 服务里同名的 `send_message`/`spawn_agent` 会被误判为 host handoff。

- 新增 `guardianRootHandoffNamespaceAllowed(item, toolNamespace)`（`appserver/guardian_root_handoff.go`）：读取 `item.Namespace`，缺失时回落到 `Data["namespace"]`；空值、`collaboration`、`protocol.DefaultFunctionNamespace`（`functions`）放行，等于配置的 tool namespace 放行，其余拒绝。
- 该门控只作用于记录下来的直接调用；嵌套 `executed_tool_calls` 与 Rust 一样不做 namespace 过滤（Rust 对嵌套调用仅认 `executed_tool_call_metadata` 里记录的名字与参数）。

## 三、判据与佐证边界

- 新增用例 `TestGuardianRootHandoffRespectsRecordedNamespacesLikeRust`（`appserver/guardian_root_handoff_test.go`）：缺省/`collaboration`/`functions`/配置命名空间 → 产出边界；`mcp__slack`、任意其它命名空间 → 不产出；命名空间只出现在 `Data["namespace"]` 的原始载荷 → 同样拒绝。
- 反向验证：注释掉门控后，`mcp__slack` 与其它命名空间两个子用例报 `boundaries = []uint64{0x1}, want no handoff`；恢复后 `go test ./appserver -run 'GuardianRoot|Guardian'` 全绿。
- 绿：`go build ./...`、`gofmt`。
- 佐证边界：快照无 git 历史，无法确认 `root_handoff.rs` 就出自 `#65325`；但它是快照里唯一的 handoff 识别实现，Go 侧逐条对齐后判为 equivalent/complete。Rust 的 `code_mode_name_for_tool_name` 映射在 Go 里由 `guardianRootHandoffToolName` 的前缀剥离等价实现，未逐字对照。
