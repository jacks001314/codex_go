import pathlib

path = pathlib.Path("update/plan_2026_12_25.md")
text = path.read_text(encoding="utf-8")
entry = """
### 续写前检查迟到 steering 输入 (#70124 `d66344e076`)

- 改动：`turn/agent_loop.go` — 记录 `canTakeInput`（工作预算仍允许接管输入）与 `drainedInput`（本轮排空到输入），并把 instant-interrupt 的抢占信号 `BeginStepPreempt` 提前到采样计时之前创建；在采样开始前若 `stepPreempt` 已取消、且属于「续写兜底」场景（`iteration > 0 && canTakeInput && !drainedInput`），则停止 watcher、回退迭代计数并 `continue` 重新收集输入，对应 Rust `StepSelection::AfterSteerCheck`（首轮 opener 始终先发 prompt，即使只是上下文 opener）。
- 回归测试：`turn/late_steer_recheck_like_rust_test.go` — `TestAgentLoopRechecksLateSteerBeforeContinuationLikeRust`（续写准备期到达的 steer 不再触发一次立刻被打断的请求，且不消耗迭代数，`requests == 2`、`result.Iterations == 2`）、`TestAgentLoopLateSteerWithoutInstantInterruptStillReachesRequestLikeRust`（关闭 instant interrupt 时迟到 steer 仍经普通通道送达）。
- 验证：`go build ./turn`、`go vet ./turn` 通过；`go test ./turn -count=1` 通过；`go test ./appserver -run 'TestAgentLoop|TestTurn|TestSteer|TestInstantInterrupt' -count=1` 通过。移除循环改动时新测试失败（`requests = 3`），确认覆盖到位。

### 续写前迟到 steering 的步骤设置保留 — 尚未对齐

- Rust 同一提交还引入 `capture_speculative_step_context` / `set_last_known_step_context`，让 `Interrupt` hook 在新步骤通过 steering 检查或 `UserPromptSubmit` 接受输入前仍读到上一步设置。Go 侧目前没有按步骤捕获的 settings 结构（`hookTurnAttribution` 注释已说明用回合级设置），本次先落地上面的超时/重新收集行为，步骤级设置保留留待后续对齐。
"""
assert "### 续写前检查迟到 steering 输入" not in text
path.write_text(text.rstrip("\n") + "\n" + entry, encoding="utf-8", newline="\n")
print("plan updated")
