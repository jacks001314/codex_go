# 状态文档索引

> 这是索引，不是口径。最后核对：2026-12-06（Windows lane）。
> 读契约状态请看 `parity/contracts/manifest.json`；`update/` 下所有数字都是写作当天的快照，包括本文第 2 节。

## 1. 权威来源

| 文件 | 管什么 | 什么时候读它 |
| --- | --- | --- |
| `parity/contracts/manifest.json` | 契约清单：`id` / `status` / `verifier` / `rustPaths` / `goPaths` | 判断某条契约当前是什么状态、由哪个用例守 |
| `parity/commits.json` | 上游提交面（`rustFromExclusive` → `rustToInclusive`） | 判断账本追到哪一条上游提交 |
| `parity/baseline.json` | 当前对齐目标（Rust target、平台矩阵、认证阈值） | 判断"对的是哪个 pin" |
| `parity.json` | **最后一次全量认证**的 Rust/Go SDK 基线快照 | 判断上次认证的时间与内容；**不是**当前增量状态 |
| `parity/domains.json` | 按行为域的实现状态与验收口径 | 判断某个域是否闭环 |

## 2. 当前计数（2026-11-08，账本记录）

| 项 | 值 |
| --- | --- |
| 契约总数 | 259 |
| `complete` | 256 |
| `partial` | 3 |

本表只是索引：与 `manifest.json` 不一致时**以 manifest 为准**，并顺手改这里。

> 2026-11-08 状态变更：`cloud-image-messages-and-draft-handoff` → `cloud-image-messages`（改名，砍掉 draft 那半：Rust `cloud-client/src` 里 `draft` 零命中，本 pin 无对应物）→ **complete**；故 partial 由 5 条降为 4 条。

> 同日再两条转 complete：`sidebar-chooser-list-bindings-and-hover`（条带点击的 y 原点已从常量 0 改为渲染回填的 `sidebarTabStripTop`，verifier 增补 `TestSidebarTabStripMouseHitFollowsRenderedOriginLikeRust`）、`release-prerelease-cleanup`（与 Rust 同等证据强度：Rust 自己的 `test_releases.py` 也是 `gh` 替身级证据；已落 tag 守卫 exit 5 与稳定 draft 差异用例）→ 136 / 2；随后 `typed-prompt-markdown-render` 补齐三处可见差异（prompt 底色在内层 `\x1b[0m` 后重注入、markdown 行按视口换行、修掉双 gutter `› › `）→ **137 / 1**。

### 2.1 三条 partial

`manifest.json` 的 `residual` 字段是欠账口径的唯一权威来源（`parity/alignment_control_test.go` 的
`TestAlignmentContractInventoryIsTraceable` 要求每条非 `complete` 契约都写出 residual，空值会让门禁变红）。
下表只是索引，逐条原文见 manifest。

| 契约 | 归属 | 现状 |
| --- | --- | --- |
| `mcp-network-policy-derivation` | ledger residual | 推导 ①② 未实现（proxy `ProxySettings` 无活句柄、execpolicy 无 clone 语义），且上游本 pin 的 `NetworkProxySpec::mcp_network_policy` 无生产调用者，无 ground truth 可对齐；已落的是 deny 先发布/`persistMu` 串行/宿主级发布表这半。 |
| `sidebar-chooser-files-and-paths` | ledger residual | #61919：缺每面板 `rendered_completion_turn_ids`（侧栏跨旧页无完成分隔去重）、cloud 旧页按 item split（Go 只按整轮分组）。 |
| `sidebar-document-preview` | ledger residual | 同上 #61919 分页边界（两条 sidebar 契约同因判 partial）。 |

### 2.2 不进 manifest、也不算欠账的结构性 residual

| 项 | 口径 |
| --- | --- |
| `guardian-v3-evidence-retrieval` | 上游 `ext/guardian-v3` 的 selection / retrieval / delivery 在本 pin 只有 crate API 与集成测试，宿主（core / app-server）未接线；Go 侧无对应物。双方都不可达，等上游接线。 |

## 3. `update/` 里哪些该看

### 3.1 当前（可引用）

| 文档 | 作用 |
| --- | --- |
| `README_status_index.md` | 本文件：索引与计数口径 |
| `plan_2026_12_06_slash_diff_alignment.md` | 2026-12-06 `/diff` 三提交落地（#64616 / #65094 / #65211）：worktree root、`core.quotePath` 解码、暂存段，以及"单文件失败即中止"的语义纠正 |
| `plan_2026_12_06_workload_identity.md` | 2026-12-06 workload identity 登录 TLS 失败暴露（#65145）：证书指引文案 + transient 口径 |
| `plan_2026_12_06_live_palette.md` | 2026-12-06 终端实时配色刷新（#65221 / #65238）：palette source 六相位状态机、2031 订阅、焦点/主题刷新、编辑器与挂起交接 |
| `plan_2026_12_06_startup_color_replies.md` | 2026-12-06 启动期配色回复延迟到达（#65159）：歧义 ESC 门控、两秒窗口到期放行、经 ultraviolet 解析器不漏按键/不漏文本 |
| `plan_2026_12_06_backend_scoped_reconnect.md` | 2026-12-06 重连恢复范围收窄（#65154，**partial**）：停放请求与审批队列按 backend 收窄、跨 backend 切换的语音守卫；残差见文内第 3 节 |
| `plan_2026_12_06_alignment_backlog.md` | 2026-12-06 对 Rust 的功能缺口清单与分批对齐计划：原始 38 条 pending 按域分组、6 项结构性残差、270 条未登记面、9 个批次与完成定义；含批次 0 复核结果（5 条已落地改判）与真值可得性说明 |
| `plan_2026_12_06_conversation_width.md` | 2026-12-06 对话区最大宽度（#65216）：`tui.max_conversation_width`（20..=65535，低于下限的自定义报错）、transcript/composer 按 cap 布局而终端宽度不变、热重载重排历史、分屏只收窄内容、agents overview 与居中对话框不受限 |
| `plan_2026_12_06_unicode_keybindings.md` | 2026-12-06 #65176：`normalizeKeyName` 放开到可打印 Unicode，连带改写 #65162 的「不支持」断言为「落库 ctrl-с」 |
| `plan_2026_12_06_find_filter_vim.md` | 2026-12-06 #65368：transcript 查找栏改为按光标的 Vim 编辑（i/a/I/A/h/l/0/$/x/r），由 composer 的 `/vim` opt-in |
| `plan_2026_12_06_backend_runtime_overrides.md` | 2026-12-06 #65410：按 backend 保存/采纳 cwd/approval/reviewer/profile，目的地覆盖用于准备恢复、成功后才采纳；附真值仓库说明 |
| `plan_2026_12_06_plugin_archive_telemetry.md` | 2026-12-06 #65330：安装遥测扁平字段 archive_verification/plugin_release_id，archive 失败分类为 remote_bundle_archive_verification + sub_error_type；残差见文 |
| `plan_2026_12_06_computer_use_notify.md` | 2026-12-06 #65311：复核确认 Go 已实现（helper 只收 turn 元数据、链式解包、不等待清理），补齐缺失的进程级证据 |
| `plan_2026_12_06_hosted_thread_discovery.md` | 2026-12-06 托管线程发现按 originator 过滤（#65164）：`discoverThreads` 赋值语义、pinned/overview/mention/picker/最近会话统一接线、picker 分页加载解耦；余量见文内第 4 节 |
| `plan_2026_12_06_allow_local_client_exposure.md` | 2026-12-06 #65353：`configRequirements/read` 的 `allowLocal` 客户端解码（省略≠false）、`debug config` 显式行；服务端投影与 app-server / `codex exec` 强制沿用 #65609 |
| `plan_2026_12_06_wsl_clipboard_image_paste.md` | 2026-12-06 #65362：WSL 图片粘贴经 Windows 剪贴板回退——三个 shell 名的可信解析、`Get-Clipboard -Format Image` 落 PNG、`wslpath`/mountinfo 双路映射、回退错误类别门控；GOOS=linux 构建/vet 覆盖平台接线 |
| `plan_2026_12_06_plugin_manifest_hooks.md` | 2026-12-06 #65316：插件清单 `hooks`（路径或内联）解析、多源与内联投递、根外路径拒绝、显式空数组不回退约定路径；含反向验证结论 |
| `plan_2026_12_06_guardian_review_truncation.md` | 2026-12-06 #65313：Guardian 同步评审汇总已算出的截断观测并发射 `codex.guardian.review.truncation{,.bytes}`（component/disposition + original/retained/omitted），弹性分配导出截断；含反向验证与残余（图片丢弃、历史缩短仍无观测） |
| `plan_2026_12_06_guardian_review_usage_delta.md` | 2026-12-06 #65312：评审用量改为会话累计的按 attempt 增量（逐字段 max(0)、丢 rollout units），失败 attempt 与重试都上报；含反向验证（短路/改成累计各红一次） |
| `plan_2026_12_07_guardian_root_handoff.md` | 2026-12-07 #65325：复核为 equivalent（直接/嵌套 handoff、worker 祖先匹配、3 条窗口选择已在），补 Rust 的 namespace 门控；含反向验证 |
| `plan_2026_12_07_guardian_feedback_ids.md` | 2026-12-07 #65276：失败评审报告带上 `review_id`/`reviewer_request_id`/`reviewer_response_id`（未知写 null），`decision` 与 provider ID 恒来自同一条被选中的响应，重试失败回退保留原否决的 ID；含三处反向验证与残余（`target_item_id`、异步评分器缺口） |
| `plan_2026_12_07_frozen_clock_tests.md` | 2026-12-07 #65262：判 not-applicable——Go 的 router 级用例本就 `SetClock`/`SetTimeProvider`，带日期的期望值全来自注入瞬间，剥日期再逐字节比对的写法见 `withoutDateAndTimezoneLines`；含佐证边界（读码而非运行期）与后续检查点 |
| `plan_2026_12_07_guardian_retry_session.md` | 2026-12-07 #65328：可重试失败（含重试预算耗尽）保留挂接 reviewer 会话、带分类的不可重试失败丢弃；未分类失败按 #54264 保留并记录偏离依据；含三处反向验证（含 #54264 红行）与残余 |
| `plan_2026_12_07_guardian_async_scorer_gap.md` | 2026-12-07 #65244/#65318：判 not-applicable——两处改动都在 `ext/guardian-v2/src/async_scorer`，Go 无该模块（`guardian_reviewer.go:2764` 已明记，另有结构性探针）；`async_classifier_conversation_token_limit` 在 Go 只是 legacy 键；含重判检查点 |
| `plan_2026_12_07_backend_threads_container.md` | 2026-12-07 #65340：判 not-applicable——纯状态搬迁（111 文件全是 `self.` → `self.threads.` 路径改写），两条回归用例守护的 `try_send` 满时投递（#18753）与活跃历史批不入 buffer（#33905）都早于本提交；Go 无每线程 live 通道、也无历史分页，补 `thread_event_enqueue_like_rust_test.go` 钉住「入队不阻塞 + 溢出保留最新」；含重判触发条件 |
| `plan_2026_12_08.md` | 2026-12-08 上游 `3ce8141ab3..46ce6355d1`（82 条）：落地 #66216（exec web search `id`/`call_id` 分离）、#66269（auto review 回退用户仍可保存 conversation grant，strict 除外）；#66267 判 equivalent 并补回归；其余 72 条按域排队，含 10 条 not-applicable 判定依据 |
| `plan_2026_11_08_partial_closeout.md` | 2026-11-08 partial 收口改动集（**文件中计数已过期**，见第 4 节） |
| `partial_contract_verdicts_2026_11_08.json` | 逐条 partial 的判定与红行原文（`source` 计数已于 2026-11-08 同步到 136 / 2；判定与红行仍是写作当天原文） |
| `partial_contract_mutation_evidence_2026_11_08.json` | 变异证据：把实现改回旧行为后的红行（同上，`source` 已同步） |

### 3.2 程序性参考（日期旧，方法仍适用）

| 文档 | 作用 | 备注 |
| --- | --- | --- |
| `leader_runbook_2026_10_07.md` | lane 协作、门禁、交付流程 | 2026-10-07 版，命令与路径可能已变 |
| `flake_ledger.jsonl` | 已知 flaky 用例清单 | 追加式，按需读 |

### 3.3 历史（只读，**不要引用其中的数字**）

| 范围 | 文件数 | 说明 |
| --- | --- | --- |
| `plan_20260722.md` … `plan_2026_11_08_win.md` | 398 | 每轮工作记录；里面的"契约 N 条 / partial M 条"一律是当天快照 |
| `alignment_audit_2026_10_17.md` | 1 | 2026-10-17 全量审计 |
| `coverage_audit_2026_10_07.md` | 1 | 2026-10-07 覆盖率审计 |
| `goc_cleanup_2026_10_07.md` | 1 | 2026-10-07 清理清单 |
| `handoff_2026_10_07.md` | 1 | 2026-10-07 交接说明 |
| `leader_corrections_2026_10_07.md` | 1 | 2026-10-07 纠偏记录 |

## 4. 已知失效口径

| 文档 | 旧口径 | 现口径 |
| --- | --- | --- |
| `plan_2026_11_08_partial_closeout.md` | partial 7 条 | 1 条（第 2 节） |
| `partial_contract_verdicts_2026_11_08.json` | 判定集 20 条 | 第 2 节 |
| `mutation_evidence_2026_11_08.json` | 随上一条 | 第 2 节 |

校正原则：

1. **只改计数与状态**；历史结论（谁判成什么、红行原文）一字不动。
2. 用例改名后，历史 JSON 保留旧名，加一个 `supersededBy` 指向新名，不删除旧条目：

```json
{
  "verifier": "TestSideDeveloperInstructionsAppendsExistingPolicyMatchRust",
  "supersededBy": "TestSideDeveloperInstructionsKeepExistingPolicyLikeRust"
}
```

3. 判定从 `partial` 转 `complete` 时，保留原判定依据，另加一条带日期的状态变更记录。

## 5. 维护规则

1. 新轮次不改旧文件，新建 `plan_YYYY_MM_DD_<lane>.md`。
2. 计数只在本文件第 2 节与 `manifest.json` 之间同步；历史文件里的数字不动（第 4 节那三份例外，它们是"当前"文档）。
3. 引用契约一律写 `id`，不写序号（序号会变）。
4. 文档里出现"当前 N 条"必须带日期，否则按历史处理。
