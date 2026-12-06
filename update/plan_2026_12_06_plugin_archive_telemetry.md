# #65330 远端插件归档校验写入安装遥测（2026-12-06）

Rust 提交：`76705784` Report remote plugin archive verification in install telemetry (#65330)

## 1. 上游契约（逐字取自真值仓库）

`git show 7670578` 与 `plugin-archive-verification/src/install_telemetry.rs`：

- 成功事件 `codex_plugin_installed` 增加两个扁平字段：
  `archive_verification`（`"verified"` / `"not_required"`，无归档的路径省略）、`plugin_release_id`。
- 归档校验失败：`error_type = "remote_bundle_archive_verification"`，
  `sub_error_type` = 有界失败码（`malformed_metadata`、`digest_mismatch`、`signature_mismatch`、
  `unknown_signing_key` 等），并在可用时附带 `plugin_release_id`。
- bundle 事件的 `remote_plugin_id` 优先取目录（catalog）ID，否则回退请求 ID。
- CLI 侧独立导出 `codex.plugins.archive_verification` 事件。

## 2. Go 侧落地

`telemetry/plugin_event.go`
- `CodexPluginMetadata` 增加 `ArchiveVerification *string json:"archive_verification,omitempty"`
  与 `PluginReleaseID *string json:"plugin_release_id,omitempty"`（对应上游 `#[serde(flatten)]` +
  `skip_serializing_if`）。
- `CodexPluginInstallFailedMetadata` 增加 `SubErrorType *string json:"sub_error_type,omitempty"`。

`plugin/install_telemetry.go`（新）
- `PluginInstallTelemetry{ArchiveVerification, PluginReleaseID}`；
- `PluginInstallTelemetryInstalled(verification)` → `verified` / `not_required`；
- `PluginInstallTelemetryArchiveFailed(code, releaseID)` → `("remote_bundle_archive_verification", code, telemetry)`；
- `RemotePluginIDForTelemetry(requested, catalog)` → 目录 ID 优先。

`appserver/plugin_analytics.go`
- `emitPluginStateAnalyticsEventWithTelemetry(...)`：装载归档字段后发事件；
  原 `emitPluginStateAnalyticsEvent` 以空 telemetry 委派，行为不变。
- `pluginAnalyticsInstallFailure(err)`：`errors.As` 到 `*plugin.PluginArchiveVerificationError` 时
  按上游三件套分类（error_type / sub_error_type / release id），其余错误保留 `store_invalid` /
  `store_io` 且不写 sub_error_type。

## 3. 残差（如实记录）

- **`plugin_release_id` 目前恒为空**：Go 的 `remoteInstalledPlugin.Release` 没有 release id 字段
  （上游 `RemotePluginBundleInstallError::ArchiveVerification` 带 `plugin_release_id`）。
  上游允许该字段为 None，故事件形状一致，但 Go 侧缺少可归因的 ID 来源。
- **成功事件尚未从远端包路径发出**：Go 的 `plugin/install` 走 `plugin.Install`（不校验归档），
  归档校验在 `appserver/plugin_remote_bundle.go` 的批量物化路径，该路径不发安装遥测。
  因此 `archive_verification` 的位置已就绪但当前无生产调用者填入；要闭合需让远端物化在
  router 上下文里发 installed 事件，属另一处结构改动。
- **CLI 导出 `codex.plugins.archive_verification` 未做**：Go 的独立 CLI 安装路径没有对应的
  OpenTelemetry 事件通道，本次未新增。

## 4. 验证

- `go build ./...`、`gofmt -l` 干净；`go test ./telemetry/ ./plugin/ -count=1` 通过。
- 新增 `appserver/plugin_archive_verification_telemetry_like_rust_test.go`：
  1) installed 事件携带 `verified` / `not_required`，无归档的生命周期事件不带该字段；
  2) 校验失败事件分类为 `remote_bundle_archive_verification` + `malformed_metadata`，
     非校验失败仍是 `store_invalid` 且无 sub_error_type；
  3) `RemotePluginIDForTelemetry` 目录优先、空白回退请求 ID。
- `go test ./appserver/ -run "PluginInstalledEventCarries|PluginInstallFailedEventClassifies|RemotePluginIDForTelemetry"` 通过。
