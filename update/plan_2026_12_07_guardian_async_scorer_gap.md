# Guardian v2 异步评分器缺位：#65244 / #65318 判 not-applicable（2026-12-07）

上游：`76d282ae` "Use reported token usage for Guardian v2 soft resets (#65244)"、
`1bca83f8` "Reuse Guardian v2 async history after large fresh reviews (#65318)"。
两条都判 **not-applicable**：Go 没有 Guardian v2 异步评分器，两处改动没有可对齐的宿主。

## 一、真值

`#65244`（7 个文件，全部在 `ext/guardian-v2/src/async_scorer/`）：

- `sampler.rs` 引入 `RetainedHistory { items, reported_tokens }` 取代裸 `Vec<ResponseItemEnvelope>`。
- `sampler/execution.rs` 在 `ResponseEvent::Completed { token_usage }` 上取
  `usage.tokens_in_context_window()`，>0 才记为 `reported_tokens`。
- `conversation.rs` 的软重置判定改为：
  `estimated_prefix > 0 ⇒ reported_prefix.unwrap_or(estimated_prefix) + new_tokens <= reset_token_limit`；
  硬输入上限与指标仍用保守的全请求估算。

`#65318`（8 个文件）：

- 同样是 `async_scorer/{conversation,request,sampler}.rs`：本次 fresh review 若上报用量已达
  `async_classifier_conversation_token_limit`，允许后续请求再涨 20,000 token（天花板锚定在 fresh review）；上报用量缺失、
  或下一请求会截断 elastic 上下文/丢弃整条转录条目时重建。
- `guardian-context/src/preparation/transcript.rs` 加 `TruncationObservation::is_omitted_transcript_entry()`
  （`retained_bytes == 0` 且 component 为 `transcript_message`/`transcript_tool`）——本提交里它唯一的消费者是异步评分器的重建判定。
- 其余是 `features/src/feature_configs.rs` 与 `protocol/src/openai_models/guardian_v2.rs` 的文档措辞（把
  `async_classifier_conversation_token_limit` 描述成软重置上限）。

## 二、Go 侧为何没有挂点

- Go 没有任何异步评分器实现：`rg -n 'async_scorer' --glob '*.go'` 只命中一处注释
  （`model/websocket_pool_like_rust_test.go:74` 引用 Rust 的 `connection_pool.rs` 复用分支），
  没有 `RetainedHistory`、`reported_tokens`、软重置窗口或 20,000 token 允许量。
- 代码里已明记：`appserver/guardian_reviewer.go（`Go has no async scorer` 注释处）` —— "Go has no async scorer"。
  已有结构性探针 `TestGuardianReviewHasNoAsyncApprovalRaceLikeRust`（`appserver/guardian_async_approval_like_rust_test.go`）
  把「Go 没有 async 审批/评分机制」钉成 N-A 结论。
- `async_classifier_conversation_token_limit` 在 Go 只作为 legacy 配置键出现
  （`config/legacy_fields_table.go:85`、`:451` 的字段名单），没有读取方，因此也没有「软重置上限」这一行为可改。
- `state.TranscriptTruncationObservation`（`state/guardian_profile.go:319`）已有同构的
  `Component`/`OriginalBytes`/`RetainedBytes`，理论上可加 `IsOmittedTranscriptEntry()`；但它的唯一消费者是异步评分器的重建
  判定，单独落地只会成为无调用方的死代码，故不预先添加。

## 三、判据与佐证边界

- 结论是「无处可对齐」而不是「已实现」：本轮没有代码产出。
- 佐证是读码 + 已有结构性探针，不是运行期对比：两条改动都发生在 Go 不存在的模块内部；Go 侧同名配置键无读取方。
- 未做：没有尝试「把异步评分器整体搬进 Go」——那是新功能而非对齐，且上游该模块在本 pin 的宿主接线方式与 Go 的单一路径评审
  （`modelGuardianReviewer.reviewOutcome`）不同构。

## 四、残余与后续检查点

- 若将来 Go 引入异步评分器（或把纯同步评审拆出异步分类路径），`#65244`/`#65318` 必须重判，并连带补
  `is_omitted_transcript_entry` 这一判定。
- 同步评审侧的软重置不受影响：Go 的同步路径没有「复用已完成的评分会话」这一概念，每次都重放完整转录
  （这也是 `#65318` 想避免的成本，只在异步侧存在）。
