# Rust #65276：Guardian 失败报告关联 review / response ID（2026-12-07）

上游：`1396b2e0` "Correlate Guardian failure reports with review and response IDs (#65276)"，
真值 pin `3ce8141ab3` 的 `git merge-base --is-ancestor` 成立，即该改动在快照内。
Go 落点 `appserver` 的失败评审反馈记录。

## 一、真值

Rust 侧三处：

- `ext/guardian-reviewer/src/feedback.rs`：`ReviewFeedbackRecord` 新增 `review_id`、`reviewer_request_id`、
  `reviewer_response_id`；`FailedReviewFeedback` 从只留 `decision: Option<&str>` 改为持有
  `response: Option<&GuardianReviewResponse>`，`into_record` 从该 response 的 `inference` 取
  `request_id`/`response_id`，`decision` 仍取 `response.raw()`。
- `ext/guardian-reviewer/src/outcome.rs`：`GuardianReviewResponse` 新增 `inference: Option<ReviewInference>`
  （`request_id: Option<String>`、`response_id: String`）。
- `ext/guardian-reviewer/src/reconsideration.rs`：`DenialResample` 改为 `ReviewResponseSelection`，
  `record_completion(request_id, response_id, candidate)` 记住本次推理的 ID；被选中的替代 response
  拿走这份 ID，未选中的（首次否决）连同 ID 一起留在 `ProvisionalDenial` 里，
  `finish` 时若最终 outcome 有 response 就把剩余 ID 附上。于是重试失败回退到原否决时，报的是原否决的 ID。
- 宿主侧：`core/src/guardian/review_request.rs` 在 `prepare_approval` 里写 `context.review_id = Some(review_id)`；
  `core/src/client.rs` 把 `x-request-id` 带进 `SamplingStream.upstream_request_id`；
  `response_resampling.rs` 的 `record_completion` 调用点传入 `request_id` 与 `response_id`。

序列化上 Rust 对这三个字段没有 `skip_serializing_if`，未知时写出 `null` 而不是丢键。

## 二、Go 落地

- `appserver/guardian_feedback.go`：
  - `guardianReviewFeedbackRecord` 增 `ReviewID`、`ReviewerRequestID`、`ReviewerResponseID`
    （指针 + 无 `omitempty`，未知写 `null`，与 Rust 同形）。
  - `guardianReviewFeedbackCapture` 增 `reviewID`/`requestID`/`responseID`，并新增
    `selectResponse(*model.AgentResponse)`：一次写入「成为最终决策的那条响应」的原文与它的
    `RequestID`（宿主读 `x-request-id`，`model/responses_agent.go`）和 `ResponseID`（SSE `response.completed`）。
  - 抽出 `guardianFeedbackOptional`，`guardianFeedbackDecision` 复用它，避免两份同样的空值判定。
- `appserver/guardian_reviewer.go`：
  - `reviewOutcome` 在 `store.StartWithReason` 成功后把 `event.ID`（即评审开始时分配给本次审批的 review ID）
    写入 `feedbackCapture.reviewID`。
  - 两处原本只写 `decisionText` 的位置（parse_error 的 fail-closed、以及最终 denied）改为
    `feedbackCapture.selectResponse(response)`，保证 `decision` 与其 provider ID 永远来自同一条响应。

reconsideration 的回退语义在 Go 里天然成立：`reconsiderGuardianDenial` 只在第二个评估有效时
才把 `response`/`assessment` 换成第二条响应，重试非法时 `response` 仍是原否决，因此
`selectResponse(response)` 报的正是「站立的那条否决」及其 ID。

## 三、判据与佐证边界

- 新增 `appserver/guardian_review_feedback_ids_like_rust_test.go`：
  - `TestGuardianReviewFeedbackCarriesReviewAndProviderIDsLikeRust`：三个字段按值写出，`decision` 仍是原始评估文本。
  - `TestGuardianReviewFeedbackKeepsUnknownCorrelationFieldsNullLikeRust`：无评审/无 provider 响应时三键仍存在且为 `null`。
  - `TestGuardianReconsiderationReportsTheSelectedDenialIDsLikeRust`（端到端跑 `review`）：
    「有效的第二条否决」报 `second-denial`/`req-second` 与 `review_id == 启动事件 ID`；
    「非法重试」仍报 `first-denial`/`req-first` 与首次否决的原文。
- 反向验证（三处各红一次，随后全部恢复）：
  - 去掉最终 denied 处的 `selectResponse` → 两个子用例报
    `reviewer_response_id = (*string)(nil), want the selected second denial / the standing first denial`。
  - 给 `reviewer_response_id` 加 `omitempty` → 未知用例报 `reviewer_response_id missing from {...}`。
  - 去掉 `feedbackCapture.reviewID = strings.TrimSpace(event.ID)` → 报
    `review_id = (*string)(nil), want the announced review "guardian-review-1"`。
- 绿：`go vet ./appserver`、`gofmt -l`（三个文件均为 LF，符合 `.gitattributes` 的 `*.go text eol=lf`）、
  `go test ./appserver -run Guardian -count=1`（10.9s 全绿）、`go test ./state -run Guardian -count=1`。

## 四、残余

- `target_item_id` 仍是 Rust 有、Go 缺的字段（不属于 #65276，未在本次一并补）。
- Rust 的 `reviewer_response_id` 在 `inference` 存在时总是写出（可能为空串）；Go 把空串视作未知写 `null`。
  这只在服务端没有 `response.id` 时才有差别，记录内容更有用而非更少。
- 异步评分器（`ext/guardian-v2/src/async_scorer`）在 Go 侧不存在，因此 `#65244`（soft reset 用上报用量）
  与 `#65318`（大体积 fresh review 后复用 v2 异步历史）没有可对齐的宿主点位，仍留在 pending。
