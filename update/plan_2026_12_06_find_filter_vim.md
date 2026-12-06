# #65368 opt-in 列表过滤器的 Vim 编辑（2026-12-06）

Rust 提交：`5fa0bf09` Support Vim editing in opt-in TUI list filters (#65368)

## 1. 落点

Go 侧 TUI 的「列表过滤器」是 transcript pager 的查找栏（`/find`、Ctrl+T pager 的
`transcript_view::search`）：`tui/chatwidget/transcript_overlay_find.go`。它此前只能追加字符、
退格删末尾，没有光标，也没有 Vim 语义。

同一仓库里已有的单行 Vim 编辑器参照：
- `tui/tea/agents_overview.go` 的 `renameKey`（跟随 composer 的 `/vim`，i/a/I/A/h/l/0/$/x/Esc）；
- `tui/bottom_pane/custom_prompt_view.go` 的 `handleVimNormalKey`（另有 `r` 等待替换字符）。

过滤器按这两处的语义对齐，而不是另造一套快捷键。

## 2. 改动

`tui/chatwidget/transcript_overlay_find.go`
- `transcriptFind` 增加 `cursor`（rune 索引）、`vimInsert`、`vimReplace`（挂起的 `r`）。
- 查询编辑改为按光标进行：`insertFindText` / `deleteFindCharBeforeCursor` /
  `deleteFindCharAtCursor` / `replaceFindCharAtCursor`，每次编辑后 `refreshFindMatches()`，
  所以 Vim 编辑会像打字一样重新过滤。
- 普通模式光标落在字符上（`findNormalMaxIndex` = len-1），`h/l/0/$/x` 在此范围内移动与删除；
  `i/a/I/A` 进入插入模式，`r` 等待替换字符，Esc 在插入模式退回普通模式、在普通模式关闭查找。
- 普通模式吞掉所有可打印键，pager 的单字母绑定不会在编辑过滤器时触发（与 `editFindQuery`
  原有「其余键一律吞掉」的契约一致）。
- 非 Vim 路径行为不变：仍是末尾追加、退格删末尾，Left/Right/Home/End 不移动光标。

`tui/chatwidget/transcript_overlay.go`：新增 `findVimEnabled` 偏好位（不是会话状态，
取消查找后保留），配套 `SetFindVimEnabled` / `FindVimEnabled` / `FindVimInsert` / `FindCursor`。

opt-in 接线（`tui/tea`）：`syncOverlayFindVim()` 把 `composerIsVimEnabled()` 推给 overlay，
在 `openTranscriptOverlay`（新建与复用两条分支）和 `toggleVimMode()` 里调用。因此 `/vim` 既
决定 composer 也决定列表过滤器，这正是「opt-in」的含义。

## 3. 验证

- `go build ./...`、`go vet ./tui/chatwidget/ ./tui/tea/`、`gofmt -l` 干净。
- 新增 `tui/chatwidget/transcript_overlay_find_vim_like_rust_test.go`：
  普通模式编辑链（`i` 输入 → Esc → `0x` → `$rA` → `i` 插入 → `A` 追加）、插入模式光标语义
  （Left 后插入 `X` 得到 `aXb`、行首退格无效果）、Vim 编辑后重新过滤命中数、
  非 Vim 仍为追加语义且 Esc 直接取消、偏好位跨取消保留且新查找回到插入模式。
- 新增 `tui/tea/find_filter_vim_wiring_like_rust_test.go`：off→toggle 后已打开的 overlay 立即
  opt-in、查找过滤器进入普通模式后 `0x` 清空查询、再 toggle 退回普通编辑；以及 Vim 模式已在
  开启状态时打开 pager 即 opt-in。
- `go test ./tui/chatwidget/ -count=1` 全绿。

## 4. 保真度与残差

上游本 pin 的快照不含该实现，`parity/commits.json` 也没有 #65368 契约条目，故按提交主题的
行为面实现（过滤器是 opt-in 列表过滤器；Vim 语义与仓库内已有单行编辑器对齐）。无逐字对照。

未做：`w/b/e` 词移动、`d`/`c` 复合操作、数字计数、可视模式 —— 仓库内 `renameKey` 同样没有，
且在单行过滤栏里收益低于风险。若后续需要，`findNormalMaxIndex` 与光标原语已可直接支撑。
