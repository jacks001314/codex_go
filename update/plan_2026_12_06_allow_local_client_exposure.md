# Rust #65353：向客户端暴露托管的本地 Codex 策略（2026-12-06）

上游：`40f961b069b0a64df138a55ab393fc4803b76778` "Expose the managed local Codex policy to clients (#65353)"，`appserver` protocol。

## 一、Go 既有面（本条之前）

- `22cef70c9`（Rust #65609）已把 `allow_local` 纳入托管要求：`ConfigRequirements.LocalAllowed()` 给出「省略即允许」的判定，`ConfigRequirements.MarshalJSON` 以 `allowLocal` 布尔投影有效值，`appserver` 的 `configRequirements/read` 因此已向客户端报出该策略。
- 执行侧同时已强制：`RuntimeRouter.localSessionGate`（`thread/start`、`thread/fork`、冷 `thread/resume`）与 `exec.validateExecLocalSessionAllowed`。

## 二、残差（本条要补的）

暴露是单向的：只有 `MarshalJSON` 投影了 `allowLocal`，`ConfigRequirements` 没有对应的解码路径。任何 Go 客户端（远端 TUI 引导、daemon 兼容检查、SDK 消费者）把 `configRequirements/read` 的响应解到 `ConfigRequirementsReadResponse` 时，`AllowLocal` 恒为 nil，`LocalAllowed()` 恒为 true——即服务端 `allow_local = false` 的部署，在客户端读来仍是「允许本地会话」。这与 #65353 的 "expose to clients" 相反：策略虽然上了线，客户端却拿不到。

## 三、本次落地

- `config/api.go`：新增 `ConfigRequirements.UnmarshalJSON`，用别名类型解常规字段，再单独读 `allowLocal` 写回 `AllowLocal` 指针，保留「省略 ≠ false」的语义（省略时仍为 nil、`LocalAllowed()` 为 true；显式 false 时指针非空、判定为 false）。内部 `json:"-"` 字段照旧不上线。
- `tui/debug_config.go`：`debug config` 在要求显式给出时打印 `allow_local: <bool> (source: config requirements)`；省略时不出行，与 `allow_remote_control` 等相邻要求一致。
- 用例：
  - `config/allow_local_requirement_like_rust_test.go`：`configRequirements/read` 线形状（省略→true、显式 false、显式 true）与解码两侧（老服务端省略→允许、显式 false→拒绝）。
  - `tui/debug_config_test.go`：显式 `allow_local` 出诊断行、省略时不出行。

## 四、判据与佐证边界

- 绿：`go test ./config`、`go test ./appserver -run AllowLocal`、`go test ./tui -run DebugConfig`；`gofmt`/`go vet` 干净。
- Go TUI 没有「在本机新开本地 Codex 会话」的独立入口：远端 TUI 的会话由服务端 `thread/start` 门控，`codex exec` 走 `validateExecLocalSessionAllowed`，因此客户端拿到 `allowLocal=false` 后没有需要额外隐藏或禁用的 affordance，本条不引入 UI 开关。
- 佐证边界：本地 Rust 快照（`.tmp-rust-pin`）早于本条，无 `allow_local` 实现可逐字对照。本次按提交主题与既有 `allowLocal` 投影的结构自然落点实现，线名与默认值沿用 #65609 已确立的口径。
