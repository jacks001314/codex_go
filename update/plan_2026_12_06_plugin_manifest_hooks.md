# Rust #65316：Agent Plugins 支持清单显式声明的 hooks（2026-12-06）

上游：`f85a6e05eb` "Support explicitly declared hooks in Agent Plugins (#65316)"，Go 落点 `plugin`、`appserver` hooks。

## 一、真值

本地 Rust 快照 `.tmp-rust-pin/codex-rs/plugin/src/manifest.rs` 给出结构：

- `PluginManifestPaths.hooks: Option<PluginManifestHooks<Resource>>`；
- `PluginManifestHooks` 是 untagged 枚举：`Paths(Vec<Resource>)` 或 `Inline(Vec<HooksFile>)`，即「一组相对 JSON 路径」或「一组内联 hooks 文件」；
- `try_map_resources` 只映射 `Paths` 里的资源，`Inline` 原样带过；资源映射失败即清单加载失败。

（快照标识符被脱敏成单字母，结构与注释可读；本条按结构与提交主题实现，见第四节。）

## 二、Go 残差

`plugin/provider.go` 早已有 `PluginManifestHooksWithResources`（`IsInline` / `Paths` / `Inline`）与映射逻辑，但**从磁盘解析清单时从不填充**：`pluginManifestFile` 没有 `hooks` 字段，Agent Plugins 的 `com.openai` 扩展也不读它。下游 `PluginService.EnabledHookSources()` 只按约定产出 `hooks/hooks.json` 一个源，`hookDiscoverySource` 也只认文件路径——清单里写了 hooks 等于没写。

## 三、本次落地

- 清单解析（`plugin/marketplace_loader.go`、`plugin/manifest.go`）：
  - `pluginManifestFile` 新增 `Hooks json.RawMessage`，解析后转成 `hookPaths` / `inlineHooks` / `hooksDeclared` 并清空原始值；缓存克隆同步复制（`plugin/manifest_cache.go`）。
  - `parsePluginManifestHooks` 实现 untagged 语义：字符串数组→路径，对象数组→内联文件；**混合、空项、非数组**报清单错误。`null`/缺省 = 未声明；**显式空数组 = 声明了但无 hooks**（不回退约定路径）。
  - 传统清单（`.codex-plugin/plugin.json` 等）与 Agent Plugins 的 `extensions["com.openai"]`（或 `.codex-plugin/plugin.json` 覆盖层）都走同一解析。
- 源构造（`plugin/api.go`）：`EnabledHookSources()` 改为按插件读清单——声明了就用声明（每个路径一个源，内联则一个源带 `InlineHooks`），未声明才回退 `hooks/hooks.json`；排序键加上 `SourceRelativePath` 以保持多源稳定。`HookSource` 新增 `InlineHooks [][]byte`。
- 路径安全：`resolvePluginHookPath` 同时拒绝 `filepath.IsAbs`、`path.IsAbs`、带盘符、以 `\\` 开头的声明，并要求结果在插件根内（`pathWithinRoot`）；声明非法即丢弃该条，不静默换成约定路径。
- 发现（`appserver/hooks_discovery.go`）：抽出 `appendHooksJSONData` 供文件源与内联源共用；内联 bundle 逐条按 `plugin.json#<index>` 作 key，沿用插件指纹、`PLUGIN_ROOT`/`PLUGIN_DATA` 环境与信任流程；解析失败只出告警，与文件源一致。

## 四、判据与佐证边界

- 用例：
  - `plugin/manifest_hooks_like_rust_test.go`：声明路径（含 `./` 归一）→ 两个源、Agent 扩展内联 → 一个带 `InlineHooks` 的源、显式空数组/越界路径/绝对路径 → 零源、无声明 → 回退约定路径、混合声明 → 清单报错。
  - `appserver/plugin_inline_hooks_like_rust_test.go`：两个内联 bundle 各成一条 hook、key 以 `plugin.json#0/#1` 区分、`SourcePath` 指向清单、内联内容非法只告警。
- 反向验证：把 `EnabledHookSources` 改回「忽略声明、只用约定路径」后 `plugin` 三条用例失败；把发现里的内联分支短路后 `appserver` 两条用例失败。
- 绿：`go test ./plugin -count=1`、`go test ./appserver -run Hook -count=1`、`go build ./...`、`gofmt`/`go vet ./plugin ./appserver`。
- 佐证边界：快照只覆盖清单结构与映射（标识符被脱敏），内联 `HooksFile` 的具体字段沿用 Go 既有 `hooksJSONFileWire`（`{"hooks":{...}}`）约定，未做逐字段对照；`hooks/list` 的信任与指纹流程保持原样，本次只增加来源。
