# Rust #65313：Guardian 评审输入截断上报（2026-12-06）

上游：`55c21d76` "Record input truncation in Guardian review reports (#65313)"，Go 落点 `guardian` 同步评审（`appserver`）与弹性分配（`state`）。

## 一、真值

本地 Rust 快照 `.tmp-rust-pin/codex-rs/core/src/guardian/input_budget.rs`（`finalize`）给出同步评审的完整口径：

- 预算被接受后取走 `context.truncations`，按 `(component, disposition)` 聚合成 `BTreeMap`；
- `disposition = retained_bytes == 0 ? "omitted" : "truncated"`，同一 key 的 original/retained 字节用 `saturating_add` 累加（注释明确「覆盖全部削减阶段」）；
- 每个 bucket 先发一次 `codex.guardian.review.truncation`（inc 1，标签 `component`、`disposition`），再对 `original`/`retained`/`omitted` 三个测量各发一次 `codex.guardian.review.truncation.bytes`，桶边界取 `SECTION_COST_BOUNDARIES`（`otel/src/metrics/names.rs` 定义两个指标名）。

异步分类路径（`ext/guardian-v2/src/async_scorer/truncation.rs`）是同构实现，指标名换成 `codex.guardian_v2.classification.truncation{,.bytes}`，仅在有评分结果时发射；Go 无该异步评分器，本条只落同步侧。

## 二、Go 残差

Go 早就算出了截断观测，但全部丢弃：

- `prepareGuardianTranscriptSelection` 返回 `guardianTranscriptSelection.Truncations`（`state.TranscriptTruncationObservation{Component, OriginalBytes, RetainedBytes}`），`guardian_reviewer.go` 只在结构体里赋值，之后无人读取；
- 弹性路径的 `PrepareGuardianElasticEntries` / `retainGuardianElasticSelection` 记录 `GuardianElasticTruncation`，但 `BuildGuardianElasticPromptPartsWithSectionCosts` 在渲染后把它们一并丢弃；
- `telemetry` 里没有 `codex.guardian.review.truncation{,.bytes}` 两个指标名。

结果：评审里任何证据被缩短或整条省略，从遥测上都不可见。

## 三、本次落地

- 指标名（`telemetry/metric_names.go`）：新增 `GuardianReviewTruncationMetric` 与 `GuardianReviewTruncationBytesMetric`。
- 聚合与发射（`appserver/guardian_review_metrics.go`）：新增 `guardianReviewTruncations`，语义逐条对齐 Rust——`original <= retained` 不算削减；`retained == 0` 记 `omitted`，其余记 `truncated`；同 key 用饱和加法累积；`emitGuardianReviewTruncationMetrics` 按 `(component, disposition)` 升序（Rust 的 `BTreeMap` 顺序）发一次 counter，再发 `original`/`retained`/`omitted` 三个 `HistogramWithBounds`，边界用共享的 `GuardianContextSectionCostBoundaries`。
- 数据面（`state/guardian_elastic_prompt.go`）：新增 `BuildGuardianElasticPromptPartsWithSectionCostsAndTruncations`，在既有准入与 enclosing-call 补入之后返回 `admitted.Truncations`；原函数改为委托，行为不变。
- 接线（`appserver/guardian_reviewer.go`）：每次 `composeRequest` 先 `reset()` 再按当前 budgeting 收集——固定档取该次 attempt 的 `selection.Truncations`，弹性档取弹性选择与弹性准入的观测；enclosing-call 试验被回退时连同其截断一起回滚；最终在 `emitGuardianContextMetrics` 旁（Rust 同一位置）发射，因此只有被接受的输入才上报，重试不会重复计数。

## 四、判据与佐证边界

- 用例 `appserver/guardian_review_truncation_like_rust_test.go`：
  - `TestGuardianReviewTruncationAggregationLikeRust`：两阶段同组件累加成 1 个 counter（original 160 / retained 60 / omitted 100）、`retained == 0` 归入 `omitted`、无削减不入桶、离散 disposition 排序、三个测量均带共享边界、空集合零上报、饱和加法。
  - `TestGuardianReviewReportsAcceptedInputTruncationsLikeRust`：真实弹性评审（`sync_elastic_budgeting` + 分区最小配额合计 128000）在小配额下产出 `conversation_transcript/truncated` counter；配额放宽到条目完整时零上报。
- 反向验证：注释掉发射调用 → 集成用例报「no conversation_transcript truncation reported」；只停掉弹性观测收集 → 同样失败；恢复后全绿。
- 绿：`go test ./appserver -run Truncation -count=1`、`go test ./state ./telemetry ./config -count=1`、`go build ./...`、`gofmt`、`go vet ./appserver ./state ./telemetry`。`go test ./appserver` 全量仅剩 3 条与本条无关的既有环境失败（`TestSkillsServiceIncludesBundledSystemSkillsRoot`、`TestExecutorCapabilityDiscoveryV2AcquiresInertInventoryAndReusesTurnCacheLikeRust`、`TestRuntimeRouterStandaloneWebSearchLegacyLiveModeMatchesRustFixture`），已在 `24b2f782e` 的独立 worktree 上复现。
- 佐证边界：Rust 的 `component` 取值是它自己的 section id 集合（`conversation_transcript`、`retained_user_instructions`、`transcript_image` …），Go 沿用本仓 `state` 已产生的组件名与同步段的 section id，未逐条改名对照。

## 五、残余补做（同一轮后续提交）

Rust 的同步汇总口径是「覆盖全部削减阶段」，首版只接了 profile 保留与弹性分配两处，另有四处削减在 Go 不产生观测。补做如下：

- 可选证据丢弃（`guardianDropOldestOptionalEvidence`）→ `component = conversation_transcript`、`original = 被丢弃条目载荷字节`、`retained = 0`（Rust `retain_content`）。
- 历史缩短（`guardianShortenOldestHistoricalEvidence`）→ 同 component，`original/retained` 取缩短前后的文本字节（Rust `HistoryTruncation::Allow` 臂）。
- 图片省略（`guardianRetainLastImageItem` / `guardianDropImageItems`）→ `component = transcript_image`、`retained = 0`，`original` 为被丢弃图片引用的字节数（Rust `TranscriptImages.omitted_bytes`）。
- 固定档条目上限（`applyGuardianFixedTranscriptCaps`）**不记录**，与 Rust `prepare_fixed_content` 一致（该处本就只做截断、不推观测）。

收集器相应拆成两份：`promptTruncations` 每次重建请求重置（承载当次组合的观测），`entryTruncations` 按 attempt 累积（承载对 transcript 条目本身的削减，条目本身不会被重建），发射前 `merge` 合并。

补做用例：既有集成用例 `TestGuardianReviewShortensOldestAuthorizationEvidenceLikeRust` / `TestGuardianReviewOmitsOptionalEvidenceToFitCompleteRequestLikeRust` 接上指标并断言 `conversation_transcript` 的 `truncated` / `omitted` 桶与字节；新增 `TestGuardianImageSelectionReportsOmittedBytesLikeRust`（图片引用字节）、`TestGuardianTruncationMergeLikeRust`（合并与非空判定）。反向验证：分别短路两处 `recordTranscript` 后，两条集成用例各自报「no … bucket」失败。
