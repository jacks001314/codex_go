# 对 Rust codex 的功能缺口清单与对齐计划（2026-12-06）

> 权威依据：`update/retarget_3ce8141ab3_draft.json`（pin `3ce8141ab3`，窗口 500 提交）
> 与 `parity/contracts/manifest.json`。本文件只做汇总与排序，逐条判定仍在各自的 `plan_*.md`。
> 账本口径：**153 complete / 14 pending / 1 partial / 60 not-applicable / 2 equivalent**
> （2026-12-06 批次 0 复核后：`#65173`/`#65162`/`#65351`/`#65352`/`#65367` 实际已落地，由 pending 改判 complete；
> 其后逐条落地（`#65216` 对话区最大宽度、`#65156` 浏览页脚交互判定、`#65364` Cloud 首屏历史并发、
> `#65353` 客户端读到 `allowLocal`、`#65362` WSL 图片粘贴、`#65316` 清单显式 hooks、`#65313` 评审输入截断上报、
> `#65312` 评审用量按 attempt 增量、`#65325` 根 handoff 复核改判 equivalent、`#65276` 失败报告关联 review/response ID、
> `#65262` 判 not-applicable、`#65328` 重试间保留挂接 reviewer 会话、`#65244`/`#65318` 判 not-applicable（无异步评分器）、
> `#65340` 判 not-applicable（纯状态搬迁））：
> 账本 153 complete / 14 pending），
> 另 **209 mentioned-only + 61 undocumented**（未判定，不算缺口也不算已对齐），
> 以及 `retarget_3ce8141ab3_draft.json` 的 1 条 `resolved_locally`（计入上面的 complete）。
> 计数口径与 JSON 的关系：complete = documented_complete + resolved_locally，其余逐个状态对齐。

## 1. 已登记待办（原始 38 条，按域分组；批次 0 复核后 4 条已移出，见第 6 节）

### 1.1 托管网关 OAuth（4）

| 提交 | 缺口 | Go 落点 |
| --- | --- | --- |
| `ed3678a2` #65157 | 托管网关推理复用已发现的 OAuth | `auth/`、`cloudbackend/`、`appserver/` |
| `283fca1c` #65188 | 托管网关的 OAuth 配置扩展 | `config/`、`auth/` |
| `d62166e0` #65200 | config server OAuth 发现要求 client ID —— **依赖 `#65188`**：Go 的 `[gateway]` 展开后 oauth 必定完整，discovery 只在 oauth 缺失时进入，没有可指向的 client-ID 来源，硬报错会打断 `#62824`/`#63473` 的匿名发现；须与托管网关 OAuth 配置扩展一并设计 | `auth/`、`config/` |
| `07753325` #65212 | OAuth SSH 隧道的 WebSocket 回退 | `tcptunnel/`、`websocketauth/` |

### 1.2 Guardian v2 证据链（9）

| 提交 | 缺口 |
| --- | --- |
| ~~`76d282ae` #65244~~ | soft reset 使用上报的 token 用量 —— **判 not-applicable**（Go 无异步评分器，见 `plan_2026_12_07_guardian_async_scorer_gap.md`） |
| `a5d572b6` #65312 | 在请求轮上记录 Guardian token 用量 |
| ~~`1396b2e0` #65276~~ | 失败报告与 review/response ID 关联 —— **已落地**（`appserver/guardian_feedback.go`、`appserver/guardian_reviewer.go` 的 `selectResponse`），见 `plan_2026_12_07_guardian_feedback_ids.md` |
| ~~`55c21d76` #65313~~ | 评审报告记录输入截断 —— **已落地**（`telemetry/metric_names.go`、`appserver/guardian_review_metrics.go`、`appserver/guardian_reviewer.go`、`state/guardian_elastic_prompt.go`），见 `plan_2026_12_06_guardian_review_truncation.md` |
| ~~`1bca83f8` #65318~~ | 大体积 fresh review 后复用 v2 异步历史 —— **判 not-applicable**（同上） |
| ~~`ea5f6b30` #65325~~ | Guardian 上下文识别宿主选定的 MCP handoff —— **复核为 equivalent**（`appserver/guardian_root_handoff.go`、`guardian_root_context.go`），本轮补 namespace 门控，见 `plan_2026_12_07_guardian_root_handoff.md` |
| ~~`55929580` #65328~~ | 重试间保留已挂接的 reviewer 会话 —— **已落地**（`appserver/guardian_reviewer.go` 的 `guardianReviewClassifiedNonRetryableError` + `discardReviewHistory`），见 `plan_2026_12_07_guardian_retry_session.md` |
| `d3743691` #65351 | 超大 inbox post 以截断证据投递 |
| `411e0f62` #65352 | 按序列化 JSON 体积裁剪证据 |

### 1.3 TUI 输入与渲染（9）

| 提交 | 缺口 |
| --- | --- |
| `7fbe0a80` #65162 | 非 ASCII 键盘布局下的 Ctrl+C / Ctrl+D |
| ~~`0d17a472` #65176~~ | 键位支持 Unicode 字符 —— **已落地**（账本 complete） |
| ~~`18059127` #65216~~ | 对话区可配置最大宽度 —— **已落地**（`tui/tea/conversation_width.go`、`app/tui_conversation_width.go`），见 `plan_2026_12_06_conversation_width.md` |
| ~~`e6a78622` #65362~~ | WSL 终端剪贴板图片粘贴 —— **已落地**（`tui/tea/clipboard_image_wsl*.go`），见 `plan_2026_12_06_wsl_clipboard_image_paste.md` |
| ~~`779a54fd` #65367~~ | Windows TUI 开启 bracketed paste —— **已落地**（bubbletea v2 默认开 paste） |
| ~~`5fa0bf09` #65368~~ | opt-in 列表过滤器支持 Vim 编辑 —— **已落地**（账本 complete） |
| ~~`2b282f5c` #65340~~ | `BackendThreads` 收敛保留的会话状态 —— **判 not-applicable**（纯状态搬迁，见 `plan_2026_12_07_backend_threads_container.md`） |
| ~~`c4c02a3b` #65410~~ | runtime override 按 backend 隔离 —— **已落地**（账本 complete） |
| ~~`9f33c83c` #65156~~ | 复用 overlay 交互判定 —— **已判定**（上游为行为等价重构，Go 无重复判定） |

### 1.4 Cloud / 多后端 / 线程（5）

| 提交 | 缺口 |
| --- | --- |
| `a3bca8a1` #65190 | 跨 TUI backend 校验线程身份 |
| `53052950` #65364 | 切换线程时并发加载 Cloud 历史 |
| `7f7a1aa1` #65186 | Cloud 语音信令与 realtime 诊断保护 |
| ~~`0e9c6552` #65311~~ | Computer Use 清理通知限定在 turn 元数据 —— **已落地**（账本 complete） |
| `ac2a31a7` #65241 | 线程启动时预取 Git attribution 策略 |

### 1.5 插件 / 工具 / 策略（3）

| 提交 | 缺口 |
| --- | --- |
| ~~`f85a6e05` #65316~~ | Agent Plugins 支持显式声明的 hooks —— **已落地**（`plugin/manifest.go`、`plugin/api.go`、`appserver/hooks_discovery.go`），见 `plan_2026_12_06_plugin_manifest_hooks.md` |
| ~~`76705784` #65330~~ | 远端插件归档校验写入安装遥测 —— **已落地**（账本 complete） |
| ~~`40f961b0` #65353~~ | 向客户端暴露托管的本地 Codex 策略 —— **已落地**（`config/api.go` 的 `UnmarshalJSON`、`tui/debug_config.go`），见 `plan_2026_12_06_allow_local_client_exposure.md` |

### 1.6 模型 provider / 计费（5）

| 提交 | 缺口 |
| --- | --- |
| `badc482b` #65168 | 自定义 model provider 的月度花费读取 |
| `986dc881` #65193 | app-server 账户限流暴露网关花费 |
| `1759ac24` #65184 | Amazon Bedrock 继承内置工具能力 |
| `d8ccc0f0` #65185 | Bedrock Runtime profile 启用 Responses Lite |
| `a7e4b42b` #65234 | 本地 provider 装配与 `codex-core` 解耦 |

### 1.7 CLI / 配置表面（3，其中 1 条复核后已落地）

| 提交 | 缺口 |
| --- | --- |
| ~~`21e643d3` #65173~~ | 移除 `codex cloud` 与 `codex apply` 命令 —— **复核后已落地**（`cli/cli.go` 的 `retiredRootCommands`），已改判 complete |
| `7aa5d4ea` #65357 | 弃用 `--config` 并限制到 legacy keys |
| `c3bef1e9` #65406 | `--oss` 与共享后台服务端并存 |

### 1.8 工程基线（1）

| 提交 | 缺口 |
| --- | --- |
| ~~`1df7f6d4` #65262~~ | 权限与技能历史测试冻结时钟 —— **判 not-applicable**（Go 用例均注入时钟，见 `plan_2026_12_07_frozen_clock_tests.md`） |

## 2. 结构性残差（不是「一条提交」，是子系统级缺口）

| 残差 | 现状 | 出处 |
| --- | --- | --- |
| 连接代际信封 | Rust `AppEvent::BackendCompletion{backend_id, generation}` + `for_connection`/`accept_backend_completion` 丢弃退役连接的完成结果；Go 的 host→TUI 消息无代际戳 | `plan_2026_12_06_backend_scoped_reconnect.md` §3 |
| 用户验证签名生命周期 | Rust 有 `prompt_cancelled` token、`UserVerificationFinished`、跨 backend 走 `try_resolve_app_server_request`；Go 只有提示渲染，无签名/验证 RPC 流程 | 同上 |
| 后台 backend 请求解析进 agents overview | Rust 落到 pending prompts 与 overview；Go 只有 `dropBackendRequest` 清理停放项 | 同上 |
| 每线程事件表 | Rust `thread_event_channels`/`temporary_structured_requests`/`pending_thread_titles`/`dispatched_requests` 按 owner 保留；Go 无这些表 | 同上 |
| 侧栏分页去重 `#61919` | 缺 per-pane `rendered_completion_turn_ids`，cloud 旧页按整轮分组 | manifest `sidebar-chooser-files-and-paths`、`sidebar-document-preview` |
| MCP 网络策略推导 ①② | proxy 无活句柄、execpolicy 无 clone 语义；上游本 pin 亦无生产调用者 | manifest `mcp-network-policy-derivation` |

## 3. 未登记面（270 条，未知风险）

`209 mentioned-only` + `61 undocumented`。按主题关键词分布（可重叠）：TUI/终端 82、执行/沙箱 36、
Guardian 34、插件/技能 34、CLI/配置 33、Cloud/后端 18、协作/语音 15、模型 provider 10、
OAuth 认证 9、app-server 协议 6。**这些「未被文档判定」，既不能算缺口也不能算已对齐**，
需要逐条判口径后才能并入上面两组。

## 4. 对齐计划（分批，按风险与依赖排序）

### 批次 0：pending 状态复核（必须先做）

本清单的 pending 状态来自当日计划表快照，已发现陈旧项：`#65173` 的语义早在
`cli/cli.go` 的 `retiredRootCommands` 里（`cloud`/`cloud-tasks`/`apply`/`a` 保留在根位置，
`--` 之后当普通文本），但账本仍记 pending。因此动手前逐条核一遍当前代码，按
「已落地 → 改判 complete」「Go 无对应结构 → not-applicable」「确实缺 → 留在队列」三档分流，
避免把时间花在重复实现上；复核结论回写账本与本文件。

### 批次 1：低风险、可独立验证（TUI 输入 + 测试基线）

`9f33c83c` #65156（先判口径）→ `1df7f6d4` #65262 → `779a54fd` #65367 → `e6a78622` #65362
→ `18059127` #65216 → `7fbe0a80` #65162 + `0d17a472` #65176（同一键位层，一起做）。

验收：每条一个 `*_like_rust_test.go`，跑 `go test ./tui/... -count=1`；Windows 相关（#65367/#65362）
必须在 Windows 上真跑一次。

### 批次 2：TUI 状态与多后端

`a3bca8a1` #65190 → `53052950` #65364 → `ac2a31a7` #65241（`#65340`/`#65410` 已出队）。

验收：涉及 backend 隔离的条目要覆盖「切换/重连不污染另一 backend」的双 backend 用例。

### 批次 3：插件、工具与策略

`f85a6e05` #65316 → `76705784` #65330 → `40f961b0` #65353 → `0e9c6552` #65311。

### 批次 4：模型 provider 与计费

`badc482b` #65168 → `986dc881` #65193 → `1759ac24` #65184 → `d8ccc0f0` #65185 → `a7e4b42b` #65234。

### 批次 5：托管网关 OAuth（四条互相依赖，建议一并设计）

`283fca1c` #65188 → `d62166e0` #65200 → `ed3678a2` #65157 → `07753325` #65212。

### 批次 6：Guardian v2 证据链

先证据体积/截断（`411e0f62` #65352、`d3743691` #65351、`55c21d76` #65313 均已落地，本条见
`plan_2026_12_06_guardian_review_truncation.md`），
再用量与关联（`a5d572b6` #65312、`76d282ae` #65244、`1396b2e0` #65276），
最后会话保留与历史复用（`55929580` #65328、`1bca83f8` #65318、`ea5f6b30` #65325）。

### 批次 7：子系统级残差

按「有 ground truth 者优先」：侧栏 `#61919` 分页去重 → `#65154` 剩余残差（连接代际信封、
后台请求解析进 overview）→ 用户验证签名生命周期（Go 需先有 RPC 流程）→
`mcp-network-policy-derivation`（上游本 pin 无生产调用者，维持 partial）。

### 批次 8：未登记面收敛

先 `mentioned-only`（已在文档出现，只需补状态），再 `undocumented`（需回读 Rust 差异判断
appliable/N-A），按域推进：TUI → 执行/沙箱 → 插件 → CLI。

## 5. 每批次的完成定义

1. `go build ./...` + `go vet` 干净；相关包 `go test -count=1` 全绿（环境相关红行须单独说明）。
2. 新增用例命名遵循 `*_like_rust_test.go`，覆盖 Rust 提交里的行为面而非仅单函数。
3. 更新账本条目状态与 `update/README_status_index.md`；新文档用 `plan_YYYY_MM_DD_<lane>.md`。
4. 判 partial 必须写残差与出处；判 not-applicable 必须写「Go 侧为何没有对应结构」。

## 6. 批次 0 复核结果（2026-12-06）

方法是先在 Go 代码里搜 PR 号（只命中 3 条已落地者），再对每条做语义探测，确认相关面是否
存在。判定四档：**已落地**（代码里已有该行为，改判 complete）、**仍缺**（相关面完全不存在）、
**相邻待复核**（有相邻实现，但缺上游那一步，需读 Rust 定夺）、**低优先**（Go 侧该缺陷机理不存在）。

| 提交 | 缺口 | 判定 | 证据 |
| --- | --- | --- | --- |
| `7fbe0a80` #65162 | 非 ASCII 布局 Ctrl+C/D | **已落地** | `tui/keymsg/base_layout.go`、`base_layout_like_rust_test.go` |
| `d3743691` #65351 | 超大 inbox 截断投递 | **已落地** | `agentboard/guardian_evidence_fit.go` |
| `411e0f62` #65352 | 按序列化 JSON 体积裁剪证据 | **已落地** | 同上 + `guardian_evidence_fit_test.go` |
| `21e643d3` #65173 | 移除 `cloud`/`apply` 命令 | **已落地** | `cli/cli.go` `retiredRootCommands` |
| `9f33c83c` #65156 | 复用 overlay 交互判定 | **低优先/疑似 N/A** | Go 无第二处重复判定（`rg overlayInteractive` 无命中） |
| `1df7f6d4` #65262 | 测试冻结时钟 | **N/A（2026-12-07 判定）** | Go 的 router 级用例走 `SetClock`/`SetTimeProvider`，`<current_date>` 期望值全来自注入值；Rust 被改的两个套件在 Go 无宿主用例 |
| `18059127` #65216 | 对话区最大宽度 | **已落地（2026-12-06 补做）** | `tui/tea/conversation_width.go`、`app/tui_conversation_width.go` |
| `0d17a472` #65176 | Unicode 键位 | 仍缺 | 仅 `#65162` 的 base_layout，无键位 Unicode 解析 |
| `779a54fd` #65367 | Windows bracketed paste | **已落地（运行时等价）** | bubbletea v2 默认开 paste（仅有 `DisableBracketedPasteMode`），`tty_windows.go` 设 `ENABLE_VIRTUAL_TERMINAL_INPUT` 与输出 VT 处理 |
| `e6a78622` #65362 | WSL 图片粘贴 | **已落地（2026-12-06 补做）** | `tui/tea/clipboard_image_wsl.go`（映射/顺序）、`clipboard_image_wsl_linux.go`（接线） |
| `5fa0bf09` #65368 | 列表过滤器 Vim 编辑 | 相邻待复核 | `tui/bottom_pane/textarea/vim.go` 存在，过滤器未接入 |
| `2b282f5c` #65340 | `BackendThreads` 收敛 | **N/A（2026-12-07 判定）** | 纯状态搬迁无行为增量；Go 无每线程 live 通道，路径改写无宿主 |
| `c4c02a3b` #65410 | override 按 backend 隔离 | 仍缺 | 无对应符号 |
| `a3bca8a1` #65190 | 跨 backend 线程身份 | 仍缺 | 无校验入口 |
| `53052950` #65364 | 并发加载 Cloud 历史 | 仍缺 | 无 `PrefetchHistory` |
| `7f7a1aa1` #65186 | Cloud 语音信令 | 仍缺 | 无信令层 |
| `ac2a31a7` #65241 | Git attribution 预取 | 仍缺 | 无 `attributionPolicy` |
| `0e9c6552` #65311 | Computer Use 通知收窄 | 相邻待复核 | `features/features.go`、`turn/tools.go` 有门控，未见通知收窄 |
| `ed3678a2` #65157 | 网关 OAuth 复用 | 仍缺 | 仅 `config/gateway_enrollment_like_rust_test.go` 提及 managed gateway |
| `283fca1c` #65188 | 网关 OAuth 配置扩展 | 仍缺 | 同上 |
| `d62166e0` #65200 | client ID 必填 | 仍缺（依赖 `#65188`） | 无 client-ID 通道；discovery 只在 oauth 缺失时进入，见 §1.1 |
| `07753325` #65212 | OAuth SSH 隧道 WS 回退 | 仍缺 | 无回退路径 |
| `76d282ae` #65244 | soft reset 用上报用量 | **N/A（2026-12-07 判定）** | 改动全在 `ext/guardian-v2/src/async_scorer/`，Go 无该模块 |
| `a5d572b6` #65312 | Guardian 用量记在请求轮 | **已落地（2026-12-06 补做）** | 会话累计用量 + 逐字段增量上报，失败 attempt 与重试均按快照 `record_verdict_usage` 口径，见 `plan_2026_12_06_guardian_review_usage_delta.md` |
| `1396b2e0` #65276 | 失败报告关联 ID | 相邻待复核 | `appserver/guardian_reviewer.go` 有重试指标，无失败报告关联 |
| `55c21d76` #65313 | 评审报告记输入截断 | **已落地（2026-12-06 补做）** | 聚合已算出的截断观测并发射 `codex.guardian.review.truncation{,.bytes}`，见 `plan_2026_12_06_guardian_review_truncation.md` |
| `1bca83f8` #65318 | v2 异步历史复用 | **N/A（2026-12-07 判定）** | 同上；`is_omitted_transcript_entry` 的唯一消费者也在异步评分器 |
| `ea5f6b30` #65325 | MCP handoff 识别 | **equivalent（2026-12-07 复核）** | 直接/嵌套 handoff 扫描、worker 祖先匹配、3 条窗口选择均已存在；本轮补 Rust 的 namespace 门控 |
| `55929580` #65328 | reviewer 会话跨重试保留 | **已落地（2026-12-07）** | 可重试失败（含预算耗尽）保留会话，带分类的不可重试失败丢弃；未分类失败按 #54264 保留，见 `plan_2026_12_07_guardian_retry_session.md` |
| `f85a6e05` #65316 | 插件清单显式 hooks | **已落地（2026-12-06 补做）** | 清单 `hooks` 解析 + 多源/内联投递，`plugin/manifest.go`、`appserver/hooks_discovery.go` |
| `76705784` #65330 | 归档校验写入安装遥测 | 相邻待复核 | `plugin/archive_verification.go`（#63487/#63489）无安装遥测上报 |
| `40f961b0` #65353 | 托管本地策略暴露 | **已落地（2026-12-06 补做）** | 服务端已投影 `allowLocal`；本轮补客户端解码与诊断，`config/api.go`、`tui/debug_config.go` |
| `badc482b` #65168 | 月度花费读取 | 仍缺 | 无 `monthlySpend` |
| `986dc881` #65193 | 网关花费进限流 | 仍缺 | 同上 |
| `1759ac24` #65184 | Bedrock 工具能力继承 | 相邻待复核 | `auth/aws_auth*.go` 有链式凭据，未见能力继承 |
| `d8ccc0f0` #65185 | Bedrock Responses Lite | 相邻待复核 | `ResponsesLite` 符号存在，Bedrock profile 门控未确认 |
| `a7e4b42b` #65234 | provider 与会话内核解耦 | 仍缺 | 结构性改造 |
| `7aa5d4ea` #65357 | `--config` 弃用 | 相邻待复核 | `config/override_usage.go` 已区分 legacy keys |

**分流结果**：已落地 10（5 条批次 0 改判 + `#65216`、`#65353`、`#65313`、`#65312` 补做 + `#65325` 复核改判）、仍缺 19、相邻待复核 8、低优先 2（其中 1 条疑似 N/A）。
批次 1 直接取「仍缺」里无依赖的 TUI 项；「相邻待复核」9 条需先读
`.tmp-rust-pin/codex-rs` 的快照源码定夺，再决定补做还是判 complete。

## 7. 真值可得性（影响批次 1 起的做法）

2026-12-06 核查了本地可用于对照的 Rust 侧材料：

- `.tmp-rust-pin/codex-rs` 是源码快照，**无 git 历史**，且 pin 早于多数待办项：快照里搜不到
  `max_width`（#65216）、`monthly_spend`（#65168）、`soft_reset`（#65244）、
  `local_codex_policy`（#65353）、`computer_use` 通知（#65311）等，说明不能用它逐字对照实现。
- 仓库内没有上游 Rust 的提交历史（`codex_core` 仅 3 个本地提交），`parity/commits.json`
  只有 sha/subject/status/evidence，没有补丁内容。
- 快照里确实含实现的部分（如 `tui/src/tui.rs` 的 `set_modes`、`windows_console`）可以用于对照，
  典型收获就是 #65367 的判定。
- 2026-12-06 追加核查 `#65312`：快照没有同名符号，但 `record_verdict_usage`（`review_session.rs`、
  `attached_review.rs` 两处）定义了确定性行为——按 attempt 增量、含失败 attempt 的消耗、逐字段不为负。
  已按该行为对齐并落地，见 `plan_2026_12_06_guardian_review_usage_delta.md`。

因此批次 1 起的保真度来源是：**提交主题给出的行为面 + 现有 Go 结构的自然落点 + 与
`*_like_rust_test.go` 风格一致的用例**；能对照快照的项优先对照，不能对照的在文档里显式标注
「按行为面实现、无逐字对照」。若需要逐字对照，需要先把上游 Rust 仓库（含 `#65xxx` 合并提交）
拉到本地，这一步目前未做。

## 8. 状态对账（2026-12-06 收尾复核）

§1 与 §6 的表格来自当日快照，其后多条已落地但表格未回写（例如 `#65176`、`#65368`、`#65410`、
`#65330`、`#65311` 都已有计划文档却仍标 pending/相邻待复核）。本节以 `retarget_3ce8141ab3_draft.json`
的 `status` 为准，逐条重列 §1 登记的 39 条；后续以本节判断队列，§1/§6 保留为历史分析。

| 提交 | 缺口 | 账本状态 | 出处 |
| --- | --- | --- | --- |
| `ed3678a2` #65157 | Reuse discovered OAuth for managed gateway inference | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `283fca1c` #65188 | Extend OAuth configuration for managed gateways | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `d62166e0` #65200 | Require a client ID for config server OAuth discovery | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `07753325` #65212 | Add WebSocket fallback for OAuth SSH tunnels | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `76d282ae` #65244 | Use reported token usage for Guardian v2 soft resets | not-applicable | `plan_2026_12_07_guardian_async_scorer_gap.md` |
| `a5d572b6` #65312 | Record Guardian token usage on the requesting turn | complete | `plan_2026_12_06_guardian_review_usage_delta.md` |
| `1396b2e0` #65276 | Correlate Guardian failure reports with review and response IDs | complete | `plan_2026_12_07_guardian_feedback_ids.md` |
| `55c21d76` #65313 | Record input truncation in Guardian review reports | complete | `plan_2026_12_06_guardian_review_truncation.md` |
| `1bca83f8` #65318 | Reuse Guardian v2 async history after large fresh reviews | not-applicable | `plan_2026_12_07_guardian_async_scorer_gap.md` |
| `ea5f6b30` #65325 | Recognize host-selected MCP handoffs in Guardian context | equivalent | `plan_2026_12_07_guardian_root_handoff.md` |
| `55929580` #65328 | Preserve attached Guardian reviewer sessions across retries | complete | `plan_2026_12_07_guardian_retry_session.md` |
| `d3743691` #65351 | Deliver oversized Guardian inbox posts as truncated evidence | complete | `update/plan_2026_12_03_ec746e0366.md` |
| `411e0f62` #65352 | Trim Guardian evidence by serialized JSON size | complete | `update/plan_2026_12_03_ec746e0366.md` |
| `7fbe0a80` #65162 | Fix TUI Ctrl+C and Ctrl+D on non-ASCII keyboard layouts | complete | `update/plan_2026_12_03_ec746e0366.md` |
| `0d17a472` #65176 | Support Unicode characters in TUI keybindings | complete | `update/plan_2026_12_03_ec746e0366.md` |
| `18059127` #65216 | Add a configurable maximum width for TUI conversations | complete | `plan_2026_12_06_conversation_width.md` |
| `e6a78622` #65362 | Fix clipboard image paste in WSL terminals | complete | `plan_2026_12_06_wsl_clipboard_image_paste.md` |
| `779a54fd` #65367 | Enable bracketed paste in the Windows TUI | complete | `update/plan_2026_12_03_ec746e0366.md` |
| `5fa0bf09` #65368 | Support Vim editing in opt-in TUI list filters | complete | `update/plan_2026_12_03_ec746e0366.md` |
| `2b282f5c` #65340 | Consolidate retained TUI conversation state in `BackendThreads` | not-applicable | `plan_2026_12_07_backend_threads_container.md` |
| `c4c02a3b` #65410 | Keep TUI runtime overrides scoped to each backend | complete | `update/plan_2026_12_03_ec746e0366.md` |
| `9f33c83c` #65156 | Reuse the transcript overlay's interaction check for its browsing footer | complete | `plan_2026_12_06_browsing_footer_interaction.md` |
| `a3bca8a1` #65190 | Validate thread identity across TUI backends | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `53052950` #65364 | Load initial Cloud history concurrently when switching threads | complete | `plan_2026_12_06_cloud_initial_history_concurrency.md` |
| `7f7a1aa1` #65186 | Add Cloud voice signaling and protect realtime diagnostics | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `0e9c6552` #65311 | Limit Computer Use cleanup notifications to turn metadata | complete | `update/plan_2026_12_03_ec746e0366.md` |
| `ac2a31a7` #65241 | Prefetch Git attribution policy when a thread starts | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `f85a6e05` #65316 | Support explicitly declared hooks in Agent Plugins | complete | `plan_2026_12_06_plugin_manifest_hooks.md` |
| `76705784` #65330 | Report remote plugin archive verification in install telemetry | complete | `update/plan_2026_12_03_ec746e0366.md` |
| `40f961b0` #65353 | Expose the managed local Codex policy to clients | complete | `plan_2026_12_06_allow_local_client_exposure.md` |
| `badc482b` #65168 | Add monthly spend reads for custom model providers | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `986dc881` #65193 | Expose gateway spend in app-server account rate limits | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `1759ac24` #65184 | Inherit bundled tool capabilities on Amazon Bedrock | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `d8ccc0f0` #65185 | Enable Responses Lite for Amazon Bedrock Runtime profiles | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `a7e4b42b` #65234 | Decouple local provider setup from `codex-core` | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `21e643d3` #65173 | Remove the `codex cloud` and `codex apply` commands | complete | `plan_2026_12_06_alignment_backlog.md` |
| `7aa5d4ea` #65357 | Deprecate `--config` and limit it to legacy keys | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `c3bef1e9` #65406 | Support `--oss` with the shared background server | pending | `update/plan_2026_12_03_ec746e0366.md` |
| `1df7f6d4` #65262 | Freeze the clock in permission and skill history tests | not-applicable | `plan_2026_12_07_frozen_clock_tests.md` |

**本节计数**：complete 20、pending 14、not-applicable 4、equivalent 1（合计 39 条登记项）。

## 9. 真值受阻项（2026-12-06 复核）

以下 pending 项本轮逐一查过 Rust 快照，均因**快照早于该提交或标识符被脱敏**而无法逐字对照，先记结论避免重复探索：

| 提交 | 快照现状 | 结论 |
| --- | --- | --- |
| `ac2a31a7` #65241 Git attribution 预取 | 只有 `app-server/src/extensions.rs` 的 `codex_git_n` / `git_n_base_url` 残留，TUI 侧预取不可定位 | 需上游源码；Go 目前无 attribution 策略面 |
| `7aa5d4ea` #65357 `--config` 弃用 | `utils/cli/src/config_override.rs` 仍是正常文案，无弃用提示 | 「限制到 legacy keys」已由 `config/legacy_override_keys.go`（#65578）实现；差的是弃用提示文案，无可抄依据 |
| `1759ac24` #65184 Bedrock 继承内置工具能力 | 有 aws-auth / Bedrock 测试套件，但脱敏后找不到能力继承符号 | 需上游源码；`appserver/bedrock.go` 无可对照实现 |

其余 pending 项（OAuth 网关四条、Guardian v2 六条、模型 provider 计费四条、`#65190`/`#65186`/`#65234`/`#65406`/`#65262`）
本轮未逐一复核，仍按 §8 的账本状态排队。
