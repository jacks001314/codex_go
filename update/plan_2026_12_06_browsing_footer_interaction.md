# 浏览页脚交互判定对齐（2026-12-06）

> 上游真值：`D:\qax\reagent\dev\git\codex` 的 `3ce8141ab3`，文件
> `codex-rs/tui/src/pager_overlay/transcript.rs`、`codex-rs/tui/src/transcript_view.rs`。

## 1. 覆盖提交

| 提交 | 标题 | Go 落地位置 |
| --- | --- | --- |
| `9f33c83cb6` (#65156) | Reuse the transcript overlay interaction check for its browsing footer | `tui/chatwidget/transcript_overlay.go`、`tui/tea/backtrack.go` |

## 2. 已落地

Rust 让浏览页脚的可见性走 `has_active_interaction()`，把「待进入选择模式 / 视口交互中」两处
重复判断收敛成与按键路由同一个判定。Go 侧的对应结构差异是：页脚不是独立字段渲染，而是
`SetHints` 直接改写两行 pager 提示，于是「浏览页脚」与「普通页脚」互相覆盖、判定各自为政。

- `tui/chatwidget/transcript_overlay.go`：
  - 新增 `browsingFooter [2]string` + `hasBrowsingFooter`，对应 Rust
    `browsing_footer: Option<Line>`。
  - 新增 `SetBrowsingHints`（浏览态安装页脚）与 `HasActiveInteraction`
    （`selectMode.active || find.active()`，对应 Rust
    `is_select_mode() || selection.is_some() || search.is_active()`）。
  - `SetHints` 现在同时清掉浏览页脚，对应 Rust `restore_bookmark` 里
    `self.browsing_footer = None`。
  - `View()` 只有在 `hasBrowsingFooter && !HasActiveInteraction()` 时才用浏览行，
    随后仍按原顺序叠加块标记与查找行提示，所以「选择模式 / 查找中」一出现，
    浏览页脚立即让位给该交互自己的提示。
- `tui/tea/backtrack.go`：`applyBrowsingHints` 改用 `SetBrowsingHints`，
  取消浏览时既有的 `restorePagerHints()` 负责清场。

## 3. 行为差异与残差

- Rust 的判定还包含 `selection.is_some()`（鼠标/文本选区）与
  `is_activity_focused()`（活动面板聚焦）。Go 的 Ctrl+T 分页器没有独立的活动面板，鼠标选区
  本身就落在 `selectMode` 上，因此这两个分支在 Go 结构里由 `selectMode.active` 覆盖；
  记录在此，避免后续把「少两个字段」误判成缺口。
- Rust 因页脚只占一行而调整了正文高度（`height - 2` vs `- 5`）。Go 的浏览页脚始终是两行
  `help + actions`，`bodyHeightFor` 不变，属于既有布局差异，本轮不改。

## 4. 验证

- 新增 `tui/chatwidget/transcript_browsing_footer_like_rust_test.go`：
  查找栏打开时浏览页脚消失且 pager 提示回归，`CancelFind` 后浏览页脚恢复；
  选择模式下浏览页脚不出现；`SetHints` 清空浏览页脚。
- 新增 `tui/tea/prompt_browsing_footer_interaction_like_rust_test.go`：
  双击 Escape 进入提示浏览 → F3 打开查找 → 页脚不含 `Browsing` 且含 `to scroll` →
  Escape 关闭查找 → 页脚恢复。
- 绿：`go test ./tui/chatwidget ./tui/tea ./parity`。
