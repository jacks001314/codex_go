import pathlib

path = pathlib.Path("update/plan_2026_12_25.md")
text = path.read_text(encoding="utf-8")
old = """### 续写前迟到 steering 的步骤设置保留 — 尚未对齐

- Rust 同一提交还引入 `capture_speculative_step_context` / `set_last_known_step_context`，让 `Interrupt` hook 在新步骤通过 steering 检查或 `UserPromptSubmit` 接受输入前仍读到上一步设置。Go 侧目前没有按步骤捕获的 settings 结构（`hookTurnAttribution` 注释已说明用回合级设置），本次先落地上面的超时/重新收集行为，步骤级设置保留留待后续对齐。
"""
new = """### 续写前迟到 steering 的步骤设置保留 — 不适用

- Rust 同一提交引入 `capture_speculative_step_context` / `set_last_known_step_context`，避免「已完成准备但未通过 steering 检查」的候选步骤覆盖 `Interrupt` hook 读到的上一步设置。Go 侧 `Interrupt` hook 走 `hookTurnAttribution`（回合级 model / permission 归属，`appserver/session_start_hooks.go`），不存在按步骤切换的候选设置，因此该风险在 Go 结构中不存在；上面的重检查逻辑落地后行为已一致。
"""
assert old in text
path.write_text(text.replace(old, new), encoding="utf-8", newline="\n")
print("plan updated")
