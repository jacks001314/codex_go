# #65176 TUI 键位支持 Unicode 字符（2026-12-06）

Rust 提交：`0d17a472` Support Unicode characters in TUI keybindings (#65176)

## 1. 根因定位

Go 侧键位规格有两个方向，只有一端被卡住：

- 事件方向：`tui/tea/keymap_runtime.go` 的 `baseKeySpecFromKeyMsg` 已把单 rune 按键拼成
  `string(r)`，再交给 `NormalizeKeybindingSpec` 规范化；大写 rune 会先补 `shift` 并 `unicode.ToLower`。
- 配置方向：`tui/keymap_config.go` 的 `normalizeKeyName` 只放行 `0x20..0x7e` 的 ASCII 单字符。

结果是非 ASCII 键在配置侧一律 `unknown key`，事件侧也因规范化失败返回空串，绑定永远不触发。

## 2. 改动

`tui/keymap_config.go` `normalizeKeyName`：单 rune 判定改为 `unicode.IsPrint(ch) && ch != '-'`。
控制字符仍被拒（`unicode.IsPrint` 排除 Cc/Cf），`-` 仍走具名 `minus`，其余具名键与 `f1..f12` 不变。

`KeymapConfig.Set` 本来就走 `NormalizeKeybindingSpec`，因此配置写入、重复检测、`KeymapActionHasBinding`
匹配、以及重映射捕获全部自动对齐到同一个拼写（小写化后的字符）。

## 3. 连带修正：#65162 的既有断言

`tui/tea/keyboard_layout_like_rust_test.go` 的
`TestRussianLayoutCtrlCStaysRawDuringKeymapCaptureLikeRust` 原先把「Cyrillic 键不受支持」
当作「原始按键未被布局回退改写」的证据。本提交让 Unicode 字符成为合法键后，该证据不再成立。

按原意改写：捕获后断言 `chat.interrupt_turn` 存下的是 `ctrl-с`（按下的 Cyrillic 键），
且提示里不出现合成的 `ctrl-c` —— 「原始按键存活」这一点仍被钉住，只是观察点从「报错」换成「落库的 spec」。

## 4. 验证

- `go build ./...`、`go vet ./tui/ ./tui/tea/`、`gofmt -l` 干净。
- 新增 `tui/keymap_unicode_like_rust_test.go`：11 条规格（含 `ö`/`Ö`/`ctrl-ö`/`shift-ö`/`alt-ü`/`super-ñ`
  与具名键回归）、4 条拒绝项（`\x01`、`\x7f`、`-`、`öö`、`ctrl-\x02`）、配置落库与重复检测、显示标签。
- 新增 `tui/tea/keymap_unicode_like_rust_test.go`：事件侧 4 条规格（`ö`/`Ö`/`ctrl-ö`/`alt-ü`）与
  「事件 spec 命中 Unicode 绑定、不同字符不命中」。
- `go test ./tui/tea/ -count=1` 全绿。
- `go test ./tui/ -count=1` 除既有失败 `TestSummaryShimmerReducedMotionAndUnknownPalette` 外全绿；
  该失败与本改动无关：把 `normalizeKeyName` 临时回滚后同样 5/5 复现（未配调色板时 shimmer 产出灰度渐变）。

## 5. 保真度

上游本 pin 的源码快照不含该实现，`parity/commits.json` 也无 #65176 契约条目，故按提交主题给出的
行为面实现：单字符键（含非 ASCII）可绑定、控制字符不可、拼写统一小写。无逐字对照。
