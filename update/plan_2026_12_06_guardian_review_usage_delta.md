# Rust #65312：Guardian 评审用量按 attempt 增量上报（2026-12-06）

上游：`a5d572b6` "Record Guardian token usage on the requesting turn (#65312)"，Go 落点 `appserver` 的 reviewer 会话与评审指标。

## 一、真值

快照里没有 `guardian_token_usage` 这类符号，但有两处同构实现可作行为真值：

- `core/src/guardian/review_session.rs::record_verdict_usage`：`analytics.token_usage = Some(token_usage_delta(start, &end))`，`start` 是 `run_sync_verdict` 之前的 `token_usage_baseline()`（会话累计 `total_token_usage`），注释写明「失败 attempt 也可能完成过一到多个模型请求」。
- `core/src/guardian/attached_review.rs`：同一条 `record_verdict_usage(&start, &mut analytics)`，且是在 `result.unwrap_or_else(...)` 之后调用，失败/超时/中止同样上报。
- `ext/guardian-reviewer/src/metrics.rs::token_usage_delta`：逐字段 `(end - start).max(0)`，且 `codex_rollout_budget_units` 不随增量携带。

即：一条评审的用量 = 该 attempt 期间 verdict 线程累计用量的增量（覆盖该 attempt 内所有模型请求），逐字段不为负，失败 attempt 也计入。

## 二、Go 残差

`appserver/guardian_reviewer.go` 原先只在解析成功的分支把 `attribution.TokenUsage` 设为**最后一次响应自身的** `response.Usage`：

- attempt 内若有多次模型请求，只有最后那次进入指标；
- 最后一次 attempt 失败（解析失败、超时、session 错误）时，整条评审的 token 用量指标为空，尽管请求已经发生并计费。

## 三、本次落地

- 会话侧：`guardianSessionRunner` 新增 `totalUsage model.AgentUsage`，每次成功响应按字段累加（`guardianAccumulateUsage`，`TotalTokens` 走 `AgentUsageTotalTokens` 兜底）；新增 `usageTotal()`（加锁）。`lastUsage`/`lastUsageTokens()` 语义不变，仍服务于图片与历史窗口估算。
- 增量语义：新增 `guardianUsageDelta(start, end)`，逐字段 `max(0)` 相减、不携带 `CodexRolloutBudgetUnits`，与 `token_usage_delta` 一致；`guardianUsageReported` 判定是否为空增量。
- 接线：每次 attempt 在模型调用前取 `usageBaseline := session.usageTotal()`，调用返回后（不论成败）用增量覆盖 `attribution.TokenUsage`；只有在没有跟踪会话（增量从未产生）时才回退到 `response.Usage`，避免覆盖已上报的增量。
- 结果：失败 attempt 也会在 `GuardianReviewTokenUsageMetric` 上留下 `total/input/cached_input/cache_write_input/non_cached_input/output/reasoning_output` 七个直方图；重试评审只报最后一次 attempt 的增量，不累加多次尝试。

## 四、判据与佐证边界

- 用例 `appserver/guardian_review_usage_delta_like_rust_test.go`：
  - `TestGuardianUsageDeltaLikeRust`：逐字段差值、收缩字段归零、rollout units 丢弃、累加与空增量判定。
  - `TestGuardianReviewReportsAttemptUsageDeltaLikeRust`：第一次 attempt 不可解析（用量 120）后重试成功（用量 37），指标报 37 而非 157。
  - `TestGuardianReviewReportsUsageOfFailedAttemptLikeRust`：每次 attempt 都返回不可解析文本（用量 16），failed-closed 评审仍报出 `total=16`。
- 反向验证：把增量上报整段短路后，失败 attempt 用例报 `reported usage = map[]`；把增量换成累计（`session.usageTotal()` 直接上报）后，重试用例报 `total=157`（期望 37）。两处恢复后 `go test ./appserver -run Guardian` 全绿。
- 绿：`go build ./...`、`gofmt`、`go test ./appserver -run 'Guardian' -count=1`。
- 佐证边界：快照无 git 历史，无法确认 `record_verdict_usage` 就出自 `#65312`；本条按快照当前行为对齐（两处调用点语义一致），若上游该提交语义另有「父轮 turn 级用量归属」，则仍需另做。Go 的 `lastUsage` 与图片/历史估算保持不变，未被本次改动影响。
