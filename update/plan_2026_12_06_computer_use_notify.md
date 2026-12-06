# #65311 Computer Use 清理通知收窄到 turn 元数据（2026-12-06）

Rust 提交：`0e9c6552` Limit Computer Use cleanup notifications to turn metadata (#65311)

## 1. 复核结论：Go 侧已实现

逐条对照 `git show 0e9c655 -- codex-rs/hooks/src/legacy_notify.rs` 与
`appserver/legacy_notify.go`：

| 上游行为 | Go 现状 |
| --- | --- |
| `ComputerUseTurnCompletion` 只含 `type`/`thread-id`/`turn-id` | `legacyNotifyHelperMetadata`，由 `legacyNotifyCommands` 在 helper 分支使用 |
| `is_computer_use_helper`：macOS 必须落在 `SkyComputerUseClient.app/Contents/MacOS/SkyComputerUseClient` 内；Windows 认 `codex-computer-use.exe` / `-arm64.exe`，无扩展名仅在 Windows 认 | `isLegacyNotifyComputerUseHelper` + `legacyNotifyPathHasSuffix`（按路径分量比较，等价 `Path::ends_with`），`runtime.GOOS == "windows"` 才放行无扩展名 |
| `previous_notifier` 只解包精确的 `--previous-notify <json argv>`，并循环解嵌套 helper | `legacyNotifyPreviousNotifier`，同样要求 `len==2` / `argv[0]=="--previous-notify"`，嵌套时要求四元组 `[helper,"turn-ended","--previous-notify",json]` |
| 保存的通知器拿到**完整** legacy payload，helper 只拿元数据 | `legacyNotifyCommands` 分别 `prepare(saved, legacyNotifyJSON(payload))` 与元数据 |
| 两个子进程都在返回前 spawn，不等清理完成 | `runLegacyNotify` → `spawnLegacyNotify` 先 `Start()` 再 `go command.Wait()`，两个都只等 spawn |

既有用例已覆盖：helper 元数据、mac 无关命令保留完整 payload、畸形链只跑清理、wire shape、
Windows 超长命令行裁剪。

## 2. 本次补的缺口

上游有一条 **Unix 进程级用例**：保存的通知器在清理仍在进行时就收到 payload。Go 侧此前没有等价
用例，只有 argv 层断言。新增 `appserver/legacy_notify_process_like_rust_test.go`：

1. `TestLegacyNotifyLaunchesSavedNotifierWhileCleanupRunsLikeRust`（仅 Unix）：
   真的写两个脚本，helper 先 `sleep 3` 再落文件，保存的通知器立即落文件。断言
   `runLegacyNotify` 在 2s 内返回、通知器在 helper 仍在睡眠时就拿到含
   `input-messages`/`last-assistant-message` 的完整 payload，而 helper 落盘只有三个字段且不泄漏
   `input-messages`/`last-assistant-message`/`cwd`。Windows 上按设计跳过（无法伪造 helper 名）。
2. `TestLegacyNotifyReturnsBeforeTheNotifierExitsLikeRust`（跨平台）：慢通知器
   （Unix `sleep 3`、Windows `ping -n 4`）下 `runLegacyNotify` 必须在 1s 内返回，钉住
   「只等 spawn」这一契约，补上 Unix 用例在 Windows 跑不了的空档。

## 3. 验证

- `go vet ./appserver/`、`gofmt -l` 干净。
- `go test ./appserver/ -run LegacyNotify -count=1 -v`：11 条全 PASS，Unix 专属那条在 Windows SKIP。

## 4. 备注

账本此前把本提交记为 pending，属于批次 0 同类陈旧项：实现早已在
`appserver/legacy_notify.go`，缺的是进程级证据。
