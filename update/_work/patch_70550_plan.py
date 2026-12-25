import pathlib

path = pathlib.Path("update/plan_2026_12_25.md")
text = path.read_text(encoding="utf-8")
entry = """
### 技能读取分页复用 cursor 指纹 (#70550 `cf78ff4bff`)

- 改动：`turn/skills_tools.go` — 新增 `skillToolFingerprint(value any) string`（保留 `skillToolCursor` 组合指纹与偏移的既有格式），`skillReadPage` 在整页快路径之后只对 `contents` 计算一次指纹，二分查找内用 `fmt.Sprintf("%s:%d", fingerprint, end)` 复用，单页返回时不做指纹计算，对应 Rust `page_response(cursor_fingerprint: impl FnOnce() -> u64)`。
- 回归测试：`turn/tools_test.go` — `TestSkillReadPageReusesCursorFingerprintLikeRust`（分页遍历所有页，断言每页 cursor 指纹等于 `skillToolFingerprint(contents)` 且偏移可被 `parseSkillToolCursor` 还原）。
- 验证：`go vet ./turn` 通过；`go test ./turn -run 'TestSkillReadPage' -count=1` 通过。

### 技能工具输出用序列化 JSON 字节度量 (#70541 `1453cc43c1`) — 无需改动

- Rust 把 `serialized_len` 从 `serde_json::to_vec(...).len()` 换成 `serialized_json_bytes`，两者都是序列化后 JSON 字节数；Go 侧 `turn/skills_tools.go` 的 `skillToolSerializedLen` 已经返回 `len(json.Marshal(value))`，行为等价，故不引入额外改动。

### 记忆笔记目录并发创建竞态修复 (#70544 `3371fa0346`) — 不适用

- Rust 改动位于 `codex-rs/ext/memories/src/local/ad_hoc_note.rs` 的 ad hoc note 目录创建；Go 侧 `memories` 包没有对应的 notes 目录/`add_ad_hoc_note` 工具（现有 `memories/extensions.go` 只有 `SeedExtensionInstructions` 与 `PruneOldExtensionResources`），无从对照移植。
"""
assert "### 技能读取分页复用 cursor 指纹" not in text
path.write_text(text.rstrip("\n") + "\n" + entry, encoding="utf-8", newline="\n")
print("plan updated")
