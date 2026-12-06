# Rust #65328：重试间保留已挂接的 reviewer 会话（2026-12-07）

上游：`55929580` "Preserve attached Guardian reviewer sessions across retries (#65328)"，
真值 pin `3ce8141ab3` 的 `git merge-base --is-ancestor` 成立。
Go 落点 `appserver/guardian_reviewer.go` 的评审收尾处置。

## 一、真值

Rust 侧三处：

- `ext/guardian-reviewer/src/retry.rs`：把 `should_retry_guardian_review` 提升为 `pub`。
  只有 `Error(Parse | StaleAuthorization)`、`Session{error_info: 限流/容量/超载/5xx/408/429/None}` 可重试；
  预算、策略、`ContextWindowExceeded` 等一律不可重试。
- `ext/guardian-reviewer/src/execution.rs`：一次 attempt 的处置——
  turn 完成但没有 agent message（`SessionFailed`）→ `Reusable`；超时/取消 → `Rollback`（打断并排空成功时）
  否则 `Discard`；事件流错误 → `Discard`。
- `core/src/guardian/attached_review.rs`：原来「只要不是 `Completed` 就 `Discard`」，
  改成「`Error(_)` 且不可重试才 `Discard`，其余沿用 attempt 自己的 disposition」。
  于是瞬时过载不再丢掉已经积累上下文（含订阅结果）的 reviewer 会话。

注意 `review_session.rs`（非挂接路径）仍对任何 `Err(outcome)` 强制 `Discard`；差别只在挂接路径，
所以本条是「挂接评审按重试策略决定会话去留」。

## 二、Go 落地

Go 只有一条评审路径，`reviewOutcome` 里的 `session` 就是线程级、带 prewarm/trunk 复用的评审会话
（对应 Rust 的挂接 reviewer）。改动放在最终 `session_error` 收尾分支：

- 新增 `guardianReviewClassifiedNonRetryableError(err)`：错误带 `codexapi.APIError` 分类且
  `guardianReviewRetryableError` 判否时返回 true。
- 该为真时调用 `session.discardReviewHistory()`（Rust `SessionDisposition::Discard`）。

行为对照：

| 失败形态 | Rust 挂接路径 | Go 现有 |
| --- | --- | --- |
| 可重试（超载/限流/容量/transport 5xx/408/429）且还有预算 | 同会话重试 | 同会话重试（未改动，`previous` 不变） |
| 可重试但预算耗尽 | `Reusable`，会话保留 | 会话保留 |
| 带分类的不可重试（策略/预算/非法请求/上下文超窗） | `Discard` | `discardReviewHistory()` |
| 未分类的会话失败 | `Discard` | 保留（见下） |

「未分类的会话失败保留会话」是对 Rust 的有意偏离：Go 这条合并路径已经承担 #54264 的契约——
失败评审仍接纳了它的转录，下一次评审必须报 `had_prior_review_context = true`。
Go 的 `SessionFailed` 不带 `error_info`，无法区分 Rust 的 `Session{error_info: None}`（挂接路径判不可重试）
与 `review_session.rs` 里「turn 已完成、disposition 仍 Reusable」两类，故按本地更强的 #54264 契约取保留。

## 三、判据与佐证

- 新增 `appserver/guardian_reviewer_retry_disposition_like_rust_test.go`：
  - `retry reconnects with the same reviewer thread`：503 失败后重试，两次 attempt 的
    `PreviousResponseID` 都是 `committed-review-response`，成功后 checkpoint 推进到 `second-verdict`。
  - `exhausted budget still leaves reusable context`：三次 503 用尽预算，checkpoint 仍是
    `committed-review-response`，归因为 `trunk_reused` 且 prior 为真。
  - `TestGuardianNonRetryableFailureDiscardsTheReviewerSessionLikeRust`：`ErrorCyberPolicy` 只调用一次，
    checkpoint 清空、归因 `trunk_new`、completed reviews 归零。
  - `TestGuardianUnclassifiedSessionFailureKeepsTheReviewerSessionLikeRust`：未分类错误保留 checkpoint。
- 反向验证（各红一次后恢复）：
  - 去掉 `discardReviewHistory()` → 不可重试用例报
    `reviewer checkpoint = "committed-review-response", want the session discarded`。
  - 去掉 `guardianReviewClassifiedNonRetryableError` 门控（改成无条件丢弃）→ 可重试耗尽用例报
    `reviewer checkpoint = "", want the reusable session kept`，未分类用例同样报红。
  - 第一版实现用 `!guardianReviewRetryableError(err)` 时，`#54264` 用例
    `TestGuardianSessionAdmitsTranscriptWithoutCompletingFailedReviewLikeRust` 报
    `had prior review context = ..., want true`——这条红行是把门控收窄到「带分类」的直接依据。
- 绿：`go vet ./appserver`、`go build ./...`、`gofmt -l`（改动的三个文件）、
  `go test ./appserver -run Guardian -count=1`（12.7s）。

## 四、残余

- Rust 测试用真实 mock server 验证「重试后仍带着订阅结果重连」；Go 侧只验证了同一 reviewer 会话
  （同一 parent response id）被复用，未断言 inbox 订阅结果在重试后仍在——`evidenceAdmitted` 等
  台账是线程级而非会话级，重试本来就不清空，但没有等价的端到端用例。
- 超时/取消的 Rust 处置是「打断并排空成功则 Rollback，否则 Discard」；Go 一律 rollback 到 checkpoint，
  这是既有偏离，本次未改。
