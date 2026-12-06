# `/diff` 对齐落地（2026-12-06）

> 上游真值：`D:\qax\reagent\dev\git\codex` 的 `3ce8141ab3`（窗口 head），文件
> `codex-rs/tui/src/get_git_diff.rs`。本文的"对齐"指的是让 Go 的 `/diff`
> 读到的行为与该文件在 head 的状态一致，不是与窗口内某一条中间提交一致。

## 1. 本轮覆盖的上游提交

| 提交 | 标题 | Go 落地位置 |
| --- | --- | --- |
| `0c28cdec2b` (#64616) | Fix untracked file handling in the TUI Git diff | `tui/get_git_diff.go`（未跟踪文件告警 + 不比较不可读输入） |
| `997204b7f9` (#65094) | Make `/diff` worktree-wide from subdirectories | `tui/get_git_diff.go` + `tui/git_path_decode.go`（worktree root 探针、`core.quotePath=true` 逐行解码、不可解码路径告警） |
| `aa433cb350` (#65211) | Show staged changes in `/diff` | `tui/get_git_diff.go`（`--cached` 对比、`Staged` / `Unstaged and untracked` 分段、暂存侧失败降级为告警、所有 `/diff` 命令无条件禁网） |

注意：`#64616` 的 `ls-files -z` 在 `#65094` 已被上游改回逐行 + 解码，因此 Go 侧
最终形态按 head 实现（`-c core.quotePath=true` + `DecodeGitPath`），而不是停在 `-z`。

## 2. 代码改动

- `tui/git_path_decode.go`（新增）：`DecodeGitPath` 复刻 `gix::quote::ansi_c::undo`
  —— 未加引号原样返回；加引号时展开 C 转义（`\n\r\tabvf"\` 与三位八进制）；
  消费长度必须等于整行，结果必须是 UTF-8，否则判为不可解码。
- `tui/get_git_diff.go`：
  - `GitDiffArgs` 抽出共享 `diff` 旗标；`GitTrackedDiffArgs` / `GitStagedDiffArgs`
    （`+ --cached`）/ `GitUntrackedDiffArgs`（只剩 `--no-index -- /dev/null <file>`）。
  - `GitUntrackedListArgs` 改为 `-c core.quotePath=true ls-files --others --exclude-standard`。
  - `GitWorktreeProbeArgs` + `gitWorktreeRootArgs`：一次探针拿到
    `--is-inside-work-tree` / `--show-cdup` / `--absolute-git-dir`，子目录运行时
    给所有 Git 命令前置 `-C <root> --git-dir=<abs> --work-tree=.`。
  - 未暂存对比、暂存对比、未跟踪清单三路并发（对应 Rust `tokio::join!`）。
  - `FormatGitDiff`：`Staged` 段在前，`Unstaged and untracked` 段仅在有内容时出现。
  - `keepGitDiffLocal`：`GIT_NO_LAZY_FETCH=1` 与 `GIT_ALLOW_PROTOCOL=""` 从"仅带
    profile 时"改为所有 `/diff` 命令无条件设置。
- 语义纠正：未跟踪文件的单文件对比失败（无法启动、状态非 0/1）现在**中止整次读取**，
  与 Rust `run_git_capture_diff(...)?` 一致。此前 Go 静默跳过该文件，注释引用的是
  `git-utils/src/info.rs` 的 `buffered` 语义 —— 那是 `git_diff_to_remote` 的路径，
  不是 TUI `/diff`。

## 3. 验证

| 命令 | 结果 |
| --- | --- |
| `go build ./...` | 通过 |
| `go vet ./tui` | 通过 |
| `go test ./tui -run 'GitDiff|Untracked|WorktreeRoot|ParseUntracked|FormatGitDiff|DecodeGitPath' -count=1` | 通过 |
| `go test ./tui -count=1` | 仅 `TestSummaryShimmerReducedMotionAndUnknownPalette` 红（见第 4 节） |
| `go test ./app -run TestRemoteDiffRunner -count=1` | 通过 |
| `go test ./parity -count=1` | 通过 |

## 4. 与本轮无关的既有红灯（不在窗口内，未改）

| 用例 | 现象 | 判断 |
| --- | --- | --- |
| `tui.TestSummaryShimmerReducedMotionAndUnknownPalette` | 断言"调色板未知就 dim"，但本机 `DetectStdoutColorLevel()` 为 truecolor，于是动画路径返回真彩色 span | 上游 `tui/src/shimmer.rs` 的 truecolor 分支同样在 `default_fg`/`default_bg` 未知时用 `(128,128,128)`/`(255,255,255)` 动画，并不 dim；红灯是测试假设与本机色彩级别不合，且 shimmer 不在本 500 提交窗口内 |
| `app.TestDebugPromptInput` | 期望的调试提示词里没有磁盘上的 `demo` skill，实际输出包含它 | 依赖本机 `~/.agents/skills` 内容，与本轮改动无关 |
