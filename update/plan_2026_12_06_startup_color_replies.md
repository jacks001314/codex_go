# 启动期配色回复延迟到达对齐（2026-12-06）

> 上游真值：`D:\qax\reagent\dev\git\codex` 的 `3ce8141ab3`，文件
> `codex-rs/tui/src/terminal_capabilities/terminal_probe.rs`、
> `codex-rs/tui/src/terminal_capabilities/terminal_probe/startup_replay.rs`、
> `codex-rs/tui/src/tui/input_boundary.rs`，以及
> `codex-rs/tui/tests/suite/startup_color_replay_tests.rs`、`startup_idle_escape_tests.rs`。

## 1. 覆盖提交

| 提交 | 标题 | Go 落地位置 |
| --- | --- | --- |
| `258e04a50a` (#65159) | Handle delayed terminal color replies without swallowing TUI input | `tui/color_reply_gate.go`、`tui/pending_color_replies.go`、`tui/startup_replay.go`、`tui/terminal_default_colors.go`、`tui/tea/terminal_replay_input.go` |

## 2. 改动

改动前 Go 的启动探针只把「已完成的 OSC 回复」从回放里剔掉，剩下的字节原样交给输入循环。
终端把回复拆到探针/实时读器两侧（或整条晚到）时，前半截在解析器里超时结算：`ESC ]` 被解成
`Alt+]`，孤立的 `ESC` 被当成 Esc 键，随后的 `11;rgb:…` 便作为文本漏进 composer，或在
reverse-i-search 里触发额外动作。

- `tui/pending_color_replies.go`（Rust `pending_color_replies`）：`PendingColorReplies` 两槽位，
  `ParsePendingColorReplies` 按 Rust 的 `MAX_REPLAYED_OSC_BYTES` 上界扫描，BEL/ST 结算槽位，
  括号粘贴内的字节不当作回复。
- `tui/startup_replay.go`：`StartupReplayInputWithReplies` 在剔除探针已消费的回复之外，回吐
  「还欠哪些槽位」；粘贴内被吞掉的合法回复同样结算对应槽位（Rust 同分支）。
- `tui/terminal_default_colors.go`：`TerminalStartupProbeResult.PendingReplies` /
  `RepliesCloseAt`，`ColorReplyWindow` = Rust 的两秒预算，`ColorReplyDeadline` 从查询时刻起算。
- `tui/color_reply_gate.go`：`ColorReplyGate` 决定「哪些尾部字节必须扣住」。规则：
  - 仍是 `\x1b]10;` / `\x1b]11;` 的合法前缀（含裸 `ESC`、`ESC]`、`ESC]1`）→ 扣住；
  - 已开的帧还没出现终止符（BEL/ST）→ 扣住；ST 的 `ESC` 与 `\` 被拆开也算未完成；
  - 出现 CAN/SUB、`ESC` 后接非 `\`、或帧内出现别的 `ESC` → 不再是回复，立即放行；
  - 完整回复结算该槽位（Rust 语义：终端答过之后，孤立的 `ESC` 不再等满窗口）；
  - 窗口过期或两槽位都结算 → 全量放行并退休，避免把用户按下的 Esc 永久扣住；
  - 扣住长度受 `maxReplayedOSCBytes` 约束（Rust `complete_color_frame_end` 同界）。
- `tui/tea/terminal_replay_input.go`：`replayInputReader` 在探针报告「仍有回复未答且窗口未过期」时
  装上 gate，回放字节也过 gate（`#65159` 的 DuringProbe 情形前缀就在回放里）。gate 生效时用
  一条 pump 协程读终端，`Read` 在「有新字节」与「窗口到期」之间择先返回：到期即放行被扣住的
  `ESC`，否则解析器会一直等下去。探针没有欠回复时完全不装 gate —— 无定时器、无额外协程，
  与改动前逐字节一致。

### 2.1 与 Rust 的已知差异（口径）

| 项 | Rust | Go |
| --- | --- | --- |
| 把未答回复交给解析器 | 升级 crossterm pin，`buffer_input_with_pending_color_replies(replay, pending, 剩余窗口)` 由解析器延长歧义 Escape 的结算 | Bubble Tea/ultraviolet 拥有解析器，无法注入新超时：改在读器侧扣住歧义字节，歧义消除或窗口关闭再放行 |
| 窗口内的完整回复 | 解析器直接吞掉，不产生事件 | 放行，由 ultraviolet 解成 `ForegroundColorMsg`/`BackgroundColorMsg`，复用 #65221/#65238 的装机路径 |
| 线程切换时的排空（`input_boundary.rs`） | 排空在 `discard_buffered_input_after_poll` 里等歧义 Escape 在窗口内结算，超时才丢弃 | Bubble Tea 独占 stdin，Go 的切换保护是按键窗口（`armThreadTransitionGuard`），本轮不动；读器 gate 保证被扣住的 Escape 在窗口内交付，不会被搁死 |
| `Event::CellSize` | 事件流显式丢弃 | Go 不发 cell size 查询；即使收到 `uv.CellSizeEvent`，也在模型 `Update` 落到「未识别消息」分支，效果相同 |
| 测试形态 | 3 条 Linux PTY 用例 + 粘贴/空闲 Escape PTY 用例（Bazel 串行 target） | 探针要求字符设备 stdin，Go 无该 PTY 夹具：等价断言落在 gate 表与读器级用例，并加一条经 ultraviolet 真解析器的端到端用例 |

## 3. 验证

| 命令 | 结果 |
| --- | --- |
| `go build ./...` | 通过 |
| `go vet ./tui/ ./tui/tea/` | 通过 |
| `go test ./tui/ -run 'TestColorReplyGate' -count=1` | 通过（2 条：18 个「扣住/放行」向量覆盖拆帧、ST 拆分、粘贴、无关 OSC、作废帧、超界、无欠账；槽位结算与窗口退休 1 条） |
| `go test ./tui/tea/ -run 'TestStartupColorReply' -count=1` | 通过（6 条：跨交接拆帧、完全晚到、空闲 Escape 到期放行、空闲 Escape 不被后续输入吞、只在有欠账时装 gate、经 ultraviolet 解析器不漏按键/不漏文本） |
| `go test ./tui/ ./tui/tui/ ./tui/tea/ -count=1` | `tui/tui`、`tui/tea` 通过；`tui` 仅 `TestSummaryShimmerReducedMotionAndUnknownPalette` 红，清空宿主 `WT_SESSION` 即通过 —— 既有的环境相关失败，与本轮无关 |

## 4. 备注

`tui/pending_color_replies.go` 与 `tui/startup_replay.go` 的解析半在上一轮已随配色刷新落盘但未接线
（`replayInputReader.PendingColorReplies()` 当时无消费者）；本轮把它接到真实行为上，条目由
pending 转 complete。

## 5. 后续观察

- `9f33c83cb6`（#65156 `Reuse the transcript overlay's interaction check for its browsing footer`）
  上游只改 `pager_overlay/transcript.rs` 一行：`!pending_select_mode && !view.has_active_interaction()`
  → `!has_active_interaction()`，`has_active_interaction` 的定义就是这两者的或，属行为等价的重构。
  Go 的 `tui/chatwidget/transcript_overlay.go` 没有 `browsing_footer`/`pending_select_mode` 这对状态
  （提示行由 `SetHints` 安装后无条件渲染，选择态在 `handleSelectMouse`/`selectPoint` 一侧），
  没有可去重的重复判定，故不据此改代码；留待后续结构性盘点时再判口径。
