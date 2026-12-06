# #65216 TUI 对话区可配置最大宽度（2026-12-06）

Rust 提交：`18059127` Add a configurable maximum width for TUI conversations (#65216)

## 1. 上游行为面

`[tui] max_conversation_width = N`（20..=65535）把 transcript 与 prompt box 收窄到 N 列，
终端本身尺寸不变：Rust 给 chat widget 的 backdrop 加右侧 inset（`viewport_width - width`），
内容左对齐、其余列留白；对话框仍按整幅终端居中。另有三处配套语义：

- 配置校验：`deserialize_max_conversation_width` 对 <20 报
  `tui.max_conversation_width must be at least 20 columns`；>65535 走 serde 的 `u16` 越界。
- 配置热重载：`config_persistence.rs` 发现 wrap width 变化就立即重排历史（无需终端 resize）。
- 分屏/总览：agents overview 占屏时不受限（`inline_backdrop_width`）；side-by-side 只对
  `paint_companion` 的 passive 内容收窄，分割线与命中区不变。

## 2. Go 落点

| 面 | 落点 |
| --- | --- |
| 配置 schema | `config/config_toml_schema.go`（新增 `configKindU16` + `minimum` 约束）、`config/config_value_validation.go`（`validateConfigFieldMinimum`） |
| 已知 `[tui]` 键 | `config/config.go`、`config/legacy_fields_table.go` |
| 主机解析 | `app/tui_conversation_width.go`（`interactiveMaxConversationWidth`、`maxConversationWidthFromValues`） |
| 设置面 | `tui/tea/model.go` 的 `SettingsWriteResult.MaxConversationWidth(Set)`、`Options.MaxConversationWidth`、model `maxConversationWidth` |
| 布局 | `tui/tea/model.go` `applyLayoutSize`（transcript / composer 用 contentWidth） |
| 绘制 | `tui/tea/conversation_width.go` 新增 `conversationWidth` / `cappedConversationWidth` / `renderCappedConversation` / `adoptMaxConversationWidth`；`viewString` 在「整幅面」早退之后分流到 `renderConversationBody` |
| 历史宽度 | `tui/tea/view_history.go` `historyWidth` |
| 分屏 | `tui/tea/side_panels.go` `renderFocusedPane` / `renderPassiveSidePane` 只收窄内容 |

Go 没有 Rust 的 rect 绘制，所以等价做法是：把对话栈按 cap 宽度布局一次，再把每行右侧补空格
回到终端宽度 —— 与 `renderConversationInset`（#58718）同一套手法，视觉上就是「内容左对齐 +
右侧留白」，光标/选择区/图片位置都在同一坐标系里。

## 3. 判定的口径

- **不做收窄的面**：overlay pager、analytics dashboard、session picker、centered modal、
  agents overview（含 dock）——它们在 `viewString` 的早退分支里，本来就不进对话栈。
  其中 centered modal 与上游快照
  `max_conversation_width_keeps_full_access_dialog_centered_over_capped_backdrop` 一致：
  cap=20 时对话框仍按 120 列居中。
- **分屏**：`cappedConversationWidth` 在 side workspace 打开时返回整幅宽度，改由每个 pane
  自己收窄内容（Rust `paint_companion` 同样只缩内容 rect）。
- **raw output mode**：上游在 raw 模式下让终端自己做换行（`HistoryLineWrapPolicy::Terminal`），
  因而 cap 对历史行不生效。Go 的帧渲染器始终自己预换行（inline 模式下也是整帧重绘），
  没有「交给终端换行」的等价路径，所以 raw 模式同样按 cap 换行；这是渲染架构差异，
  不是判定为不实现。

## 4. 验证

- `go build ./...`、`go vet ./config/ ./app/ ./tui/tea/` 干净；`gofmt` 对改动文件干净。
- `go test ./config/ -count=1`：新增 `TestValidateMaxConversationWidthLikeRust`（8 条规格：
  未设置/80/20/65535 接受，19/0 报自定义消息，70000 报 `invalid value: integer \`70000\`, expected u16`，
  字符串报 `invalid type`）与 `TestStrictTuiConfigAcceptsMaxConversationWidthLikeRust`
  （严格 `[tui]` 键 + `LoadEffectiveWithOptions` 真读回 80）。
- `go test ./app/ -run MaxConversationWidth -count=1`：`TestMaxConversationWidthFromValuesLikeRust`
  11 条（含 json.Number、越界、错类型、`tui` 非表）。
- `go test ./tui/tea/ -run MaxConversationWidth -count=1`：6 条
  - 布局数值：未设置=整幅、160/80→80、62/80→62、100/160→100、20 下限；
  - 整帧：每行仍是终端宽度（160 列），但最宽内容行 ≤80，且同一状态在 cap 下确实比未 cap 多行；
  - 热重载：`adoptMaxConversationWidth(40)` 触发重排（行数增加），清回 0 后恢复原行数；
  - 分屏：`renderFocusedPane(120,20)` 每行 120 列、内容 ≤80、终端宽度未被改动；
  - agents overview 打开时 `cappedConversationWidth()` 返回整幅；
  - 居中确认框：cap=20 / 终端 120 时，「Enable full access?」仍从第 24 列开始、
    该行仍是 120 列 —— 与上游快照“对话框按整幅居中、只有 backdrop 收窄”一致。
- `go test ./tui/tea/ -count=1` 全绿（60s）。
- `go test ./app/ -count=1`：除**既有**失败 `TestDebugPromptInput` 外全绿。该失败在 HEAD
  `04806a3a9` 的干净 worktree 上同样复现（`- demo: (file: r1/demo/SKILL.md)` 与用例期望的
  `- demo: Demo skill.` 不符，源自技能路径压缩提交），与本提交无关。

## 5. 残差

- 上游 `insert_history.rs` 的 `PreWrapAtWidth`（inline scrollback 按 cap 预换行、未超 cap 时
  退回终端换行）以及 `terminal_hyperlinks.rs` 的 `with_detected_web_links`（跨行链接保留目标）
  在 Go 没有对应结构：Go 的 inline 与 owned 走同一条帧渲染路径，transcript 一律按
  `transcript.Width` 预换行，链接目标由渲染期的 per-line hyperlink 记录携带（
  `StripThreadLinkHyperlinks` / `applyLinkHover`），不存在「投影到多行后丢失目标」的形态。
  因此这两项按「无对应结构」记录，不计为缺口。
