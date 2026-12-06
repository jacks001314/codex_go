# Rust #65362：WSL 终端剪贴板图片粘贴（2026-12-06）

上游：`e6a7862259` "Fix clipboard image paste in WSL terminals (#65362)"，Go 落点 `tui/tea`。

## 一、真值

本地 Rust 快照 `.tmp-rust-pin/codex-rs/tui/src/clipboard_paste.rs` 已含 WSL 回退，可逐条对照：

- `paste_image_to_temp_png` 先走原生剪贴板；失败且错误属于 `ClipboardUnavailable` / `NoImage` / `ImageReadFailed` 时，才进入 `try_wsl_clipboard_fallback`（编码或 IO 错误保持原状）。
- `try_dump_windows_clipboard_image` 依次尝试 `powershell.exe`、`pwsh`、`powershell`，脚本强制 UTF-8 输出，`Get-Clipboard -Format Image` 取图后存到 `%TEMP%` 的 PNG 并打印 Windows 路径，无图时非零退出。
- `convert_windows_path_to_wsl` 先认驱动号（`C:\`、`C:/`），有 `/bin/wslpath` 时用 `wslpath -u`（工作目录固定 `/`，超时 1s），缺失时按 `/proc/self/mountinfo` 第 5 字段确认 `/mnt/<drive>` 真实挂载后再拼路径，并拒绝越过挂载点的 `..`。
- 回退结果必须是可解码图片（Rust 先读尺寸），然后直接采用映射后的路径，不再复制。

## 二、Go 残差

`tui/tea/clipboard_image_linux.go` 只驱动 `wl-paste`（Wayland）与 `xclip`（X11）。WSL 下这两个后端通常拿不到图片（Windows 剪贴板不在 WSLg 的选区里），于是粘贴图片只会得到 "no image on clipboard"，`tui` 侧也没有 Windows 侧取图路径。文本复制早已有 WSL 后端（`tui/clipboard_wsl*.go`，`#61724`），图片粘贴没有对应实现。

## 三、本次落地

- `tui/tea/clipboard_image_wsl.go`（无构建标签，便于各宿主跑单测）：
  - `pasteWSLClipboardImage`：按 Rust 顺序尝试三个 shell 名，只用「可信系统位置」解析可执行文件，脚本超时沿用 `clipboardImageTimeout`；
  - `convertWindowsPathToWSL` / `windowsPathOnDefaultMount` / `mountInfoHasMountPoint` / `isWindowsDrivePath`：与 Rust 同名语义的路径映射；
  - `wslClipboardImageFallbackApplies`：只有 `ClipboardUnavailable` / `NoImage` / `ImageReadFailed` 三类错误进入回退。
- `tui/tea/clipboard_image_wsl_linux.go`：
  - `defaultWSLClipboardImageOptions` 接 `codextui.IsProbablyWSL`、`envutil.TrustedExecutable`（含 WSL 的 `/mnt/c/Windows/System32*`，但不查 PATH）、`/proc/self/mountinfo`、`/bin/wslpath`；
  - shell 经 `/bin/sh -c 'exec "$@"'` 启动（直接 spawn Windows 可执行文件在 WSL 下会卡），子进程独立进程组、`WaitDelay` 兜底，超时整组 SIGKILL。
- `tui/tea/clipboard_image_linux.go`：原生工具失败且错误属可回退类别时，调用 Windows 回退，成功即返回映射路径，否则保留原生错误（与 Rust `.or(Err(e))` 一致）。
- 用例 `tui/tea/clipboard_image_wsl_like_rust_test.go`：可信 shell 解析与参数、三个 shell 名的顺序与失败续试、非 WSL/不受信宿主不 spawn、映射文件必须可解码、`wslpath` 与默认挂载两路映射（含相对答案、越界 `..`、UNC、未挂载盘、同名普通目录）、回退错误类别门控。

## 四、判据与佐证边界

- 绿：`go test ./tui/tea -run 'WSL|Clipboard|Paste' -count=1`；`gofmt` 对本次四个文件干净。
- 交叉编译：`GOOS=linux GOARCH=amd64 go build ./tui/tea` 与 `go vet ./tui/tea` 均通过——这是本机（Windows）无法运行时对 linux 专有接线的编译级验证。
- 与 Rust 的已知差异：Rust 给 `wslpath` 单独 1s 上限，Go 复用整体 `clipboardImageTimeout`（3s），由同一个
  外层 ctx 统一收敛，不额外引入第二个截止时间。
- 佐证边界：真正的 WSL 端到端（`Get-Clipboard -Format Image` + `wslpath`）需要 WSL 宿主，本机无法执行；共享逻辑已用注入式用例覆盖，平台层只做接线，未做「把实现改回旧行为」的变异验证（旧行为是直接不存在该路径）。
