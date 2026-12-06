# 终端实时配色刷新对齐（2026-12-06）

> 上游真值：`D:\qax\reagent\dev\git\codex` 的 `3ce8141ab3`，文件
> `codex-rs/tui/src/tui/palette_source.rs`、`codex-rs/tui/src/terminal_capabilities.rs`、
> `codex-rs/tui/src/terminal_palette.rs`、`codex-rs/tui/src/tui/event_stream.rs`。

## 1. 覆盖提交

| 提交 | 标题 | Go 落地位置 |
| --- | --- | --- |
| `fc8cd2442b` (#65221) | Refresh TUI terminal colors after returning from an external editor | `tui/tui/palette_source.go`、`tui/tea/live_palette.go`、`tui/tea/external_editor.go` |
| `3a3b34c74a` (#65238) | Refresh TUI colors on terminal theme changes and focus regain | `tui/tui/event_stream.go`、`tui/tea/live_palette.go`、`tui/tea/model.go`、`tui/terminal_live_palette.go` |

## 2. 改动

改动前 Go 的配色只有启动期一次探针（`ProbeTerminalStartup` → `SetDefaultColorsFromStartupProbe`），
之后永不刷新：终端在外部编辑器期间或系统主题切换时改变深浅色，composer 底色仍是旧值。

- `tui/tui/palette_source.go`（Rust `palette_source.rs`）：
  - 常量 `PaletteStatusQuery`(`\x1b[?2031$p`)、`PaletteEnable`、`PaletteDisable`、
    `PaletteDefaultColorQuery`（OSC 10/11）。
  - 六相位状态机 `probe → await_reset → enable → listening → refresh → idle`，
    `RequestRefresh`/`Pause`/`Disable`/`Handoff`/`Query`/`Report`/`Close` 与 Rust 逐分支对应。
  - `PaletteColorReplies`：background 必需、foreground 可选（Rust `ColorReplies::colors`）。
  - `InstallPaletteColors` 宿主钩子（Rust `set_default_colors`）；仅当配色变化且已调度帧时
    `Report` 返回 `true`。
  - `ErrPaletteHandoffTimeout` 文案逐字一致：`Timed out waiting for terminal color reports. Please try again.`；
    `SuspendPaletteHandoffTimeoutMessage` 亦逐字一致。
- `tui/tui/event_stream.go`：新增 `TerminalEventColor` / `TerminalEventColorSchemeChanged` /
  `TerminalEventColorSchemeReporting`；`EventBroker.Palette`、`PauseForHandoff`、
  `TakeSuspendTimeoutMessage`、`EnablePaletteSource`（幂等）、`DisablePaletteSource`。
  `FocusGained` 只在真正重新获得焦点（`!TerminalFocused`）时 `RequestRefresh`，首次焦点保留启动配色。
- `tui/terminal_live_palette.go`：`SupportsLivePalette`（Unix + 直连 + Kitty/Ghostty/Rex + 非 SSH + 非
  screen/tmux 复用器），`supportsLivePaletteFor` / `livePaletteDirectStdout` 可注入；
  `SetLivePaletteForTest` / `SetLivePaletteStdoutForTest` 测试 seam。
- `tui/terminal_default_colors.go`：新增 `SetDefaultTerminalColors(*DefaultColors) bool`（Rust
  `set_default_colors -> bool` 的变更检测），`SetDefaultColorsFromStartupProbe` 改为委托。
- `tui/tea/live_palette.go`：模型侧订阅 —— 首次 `WindowSizeMsg` 后发状态探针；`ModeReportMsg`
  （`ansi.DECMode(2031)`）按 DECRQM 值推进相位；`ForegroundColorMsg`/`BackgroundColorMsg` 记录回复，
  status=1 时把配色写入缓存；`uv.Light/DarkColorSchemeEvent` 触发刷新；`livePaletteSupported` seam
  （默认为 `SupportsLivePalette() && TerminalDA1Supported()`，对应 Rust 的
  `supports_live_palette() && da1_supported()`）。
- `tui/tea/model.go`：`focus` 重新获得时刷新；`ExternalEditorFinishedMsg` 返回后重新探测归属。
- `tui/tea/external_editor.go`：把 `livePaletteHandoffCmd` 放在清状态与 `Exec` 之前。
- `tui/tea/job_control.go`：`Ctrl+Z` 挂起前释放订阅，恢复后 `Batch(probe, RequestCursorPosition)`。
- `tui/tea/current_archive.go`：退出前释放订阅（Rust 的 Drop/`restore_after_exit`）。

### 2.1 与 Rust 的已知差异（口径）

| 项 | Rust | Go |
| --- | --- | --- |
| 交接前排空迟到的颜色回复 | 在同一个暂停的 reader 上用 250 ms 排空，超时保持 TUI 活跃并报错 | 输入 reader 属 Bubble Tea，无法同步排空；迟到回复作为颜色事件丢弃，且已被 `Disable` |
| 退出时排空 | `wait_for_exit_reports`（DA1/DSR 屏障） | 沿用既有 `tui/terminal_exit_drain*.go`，本轮只增加 2031 关闭 |
| 平台 | `#[cfg(unix)]` | 同（Windows 走既有控制台配色探针，不订阅） |
| 订阅前置条件 | `enhanced_keys_supported && da1_supported() && supports_live_palette()` | `supports_live_palette() && TerminalDA1Supported()`：键盘增强由 Bubble Tea/ultraviolet 协商，OSC 回复不会被解析成裸 Escape |

## 3. 验证

| 命令 | 结果 |
| --- | --- |
| `go build ./...` | 通过 |
| `go vet ./tui/...` | 通过 |
| `go test ./tui/tui/ -count=1` | 通过（新增 `palette_source_like_rust_test.go` 15 条：握手、变化才重绘、缺 background 不装、主题变更不重复 enable、归属缺失回探、pause 重查、交接 disable+排空+回探、超时文案、busy reader 合流、焦点重获/首次焦点、幂等 enable、suspend 提示一次性） |
| `go test ./tui/ -run 'LivePalette|SetDefaultTerminalColors' -count=1` | 通过（3 条：Rust `live_palette_requires_a_supported_direct_local_terminal` 的 11 个向量、直连/screen 判定、缓存变更检测） |
| `go test ./tui/tea/ -run LivePalette -count=1` | 通过（8 条：探针起始与幂等 enable、非支持终端不订阅、status=2 后 enable+query、回复装机、主题事件刷新、焦点重获刷新、交接 disable+回探、退出 disable） |
| `go test ./tui/ ./tui/tui/ ./tui/tea/ -count=1` | 通过（`tui` 需清空宿主 `WT_SESSION`/`FORCE_COLOR`：`TestSummaryShimmerReducedMotionAndUnknownPalette` 是既有的环境相关失败，与本轮无关） |

## 4. 依赖

`github.com/charmbracelet/ultraviolet` 由间接依赖改为直接依赖（`theme change` 事件类型
`uv.LightColorSchemeEvent`/`uv.DarkColorSchemeEvent` 与 `tea.ModeReportMsg` 的解析都由它提供），
`go mod tidy` 仅移动该行。