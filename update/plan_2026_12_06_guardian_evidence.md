# Guardian 超大证据投递对齐（2026-12-06）

> 上游真值：`D:\qax\reagent\dev\git\codex` 的 `3ce8141ab3`，文件
> `codex-rs/ext/guardian-v3/src/delivery.rs`。

## 1. 覆盖提交

| 提交 | 标题 | Go 落地位置 |
| --- | --- | --- |
| `d374369121` (#65351) | Deliver oversized Guardian inbox posts as truncated evidence | `agentboard/guardian_inbox.go`、`agentboard/guardian_evidence_fit.go` |
| `411e0f6235` (#65352) | Trim Guardian evidence by serialized JSON size | `agentboard/guardian_evidence_fit.go` |

## 2. 改动

改动前 Go 的 `guardianEvidenceBatch` 遇到单条原文超预算时直接返回
`original evidence exceeds the model's tool-output budget`，与 Rust 相悖：Rust 会把这条原文
单独投递为「截断证据」并带上取回用的 `message_id`。本轮补齐：

- `guardianEvidenceBatch` 改按 Rust `evidence_batch` 判定：`fits = additional <= budget - bytes`，
  首条不 fit 时走截断通知路径（计数 1），后续条目不 fit 时仍按原样截断批次。
- `guardianTruncatedNotification`（Rust `truncated_notification`）：构造
  `{"sources":[{"id":…,"message_id":…,"message":"","truncated":true}]}`，把通知本身占用的字节
  从预算里扣掉，再把原文 fit 进 `message` 字段。
- `guardianFitRecord`（Rust `fit_record`）：`response_item` 才裁剪；按字段**序列化 JSON 字节数**
  降序裁剪（#65352 的核心——JSON 转义会让更短的原文占用更多预算），裁不动则退化为原文字符串摘录。
- `guardianTextFields`（Rust `text_fields`）：`message.content[].text`、
  `function_call.arguments`、`custom_tool_call.input`、`*_call_output.output`。
- `guardianFitText`（Rust `fit_text`）：按 JSON 字符串体积（去掉两个引号）二分逼近，使用
  `utils.TruncateMiddleWithMarker` 与同一个 `…[truncated]…` 标记。
- `guardianPendingEvidence` 增加 `MessageID`，由 `GuardianActorInbox.Deliver` 从队列位置填充。

## 3. 验证

| 命令 | 结果 |
| --- | --- |
| `go build ./...` | 通过 |
| `go vet ./agentboard` | 通过 |
| `go test ./agentboard -run 'GuardianFitRecord|GuardianEvidenceBatch' -count=1` | 通过（新增三条：引号密集字段先被裁剪而构建日志保持完整、超预算单条投递为截断证据、序号不符仍拒绝） |
| `go test ./agentboard -count=1` | 通过 |
