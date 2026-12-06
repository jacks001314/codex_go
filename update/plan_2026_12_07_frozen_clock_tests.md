# Rust #65262：权限与技能历史测试冻结时钟（2026-12-07）

上游：`1df7f6d4` "Freeze the clock in permission and skill history tests (#65262)"，
判为 **not-applicable**：Go 的对应测试本来就注入时钟，不存在「跨午夜改历史」这一 flake。

## 一、真值

Rust 侧只有三处，且全是测试脚手架：

- `core/tests/suite/current_time_reminder.rs`：新增 `test_codex_with_fixed_clock()` ——
  用 `CurrentTimeSource::External` + `TestTimeProvider { step_seconds: 0 }` 把环境日期钉住但不开时间提醒；
  同时给 `TestTimeProvider` 加 `step_seconds`（默认仍 60）。
- `core/tests/suite/permissions_messages.rs::catalog_permission_paths_model_change_requests`：
  把 `test_codex()` 换成 `test_codex_with_fixed_clock()`。
- `core/tests/suite/skills_extension.rs::repository_skill_grant_history`：同样替换。

动机写明：测试跨午夜时环境日期会在两轮之间变化，从而改变请求历史。

## 二、Go 侧为何没有对应挂点

Go 的时钟是显式注入的，测试不读墙钟：

- `appserver/environment_context_time_like_rust_test.go`：`threadRouter.SetClock(func() time.Time { return environmentContextTimeClock })`，
  所有 `<current_date>` 断言都对着这个固定瞬间算期望值。
- `appserver/environment_clock_removal_like_rust_test.go`：多轮（`turn-1`/`turn-2`/…）环境上下文用例通过
  `router.SetTimeProvider(&scriptedClockProvider{reads: [...]})` 逐轮喂脚本化时间戳，
  断言 `1781717655` 这个常量对应的日期与 `status="unavailable"` 标记。
- `appserver/environment_roster_lazy_like_rust_test.go`、`router_test.go` 等所有 router 级用例同样 `SetClock(fixedTime())`。
- 需要逐字节比对模板的用例会显式剥掉日期行（`withoutDateAndTimezoneLines`），因此不存在「日期进对比」的路径。
- Rust 被改的两个套件（catalog 权限路径模型切换、仓库技能授权历史）在 Go 没有同名宿主用例；
  Go 的技能目录授权用例（`appserver/skill_catalog_delta_grants_like_rust_test.go`、
  `prompt/skills_grants_like_rust_test.go`）直接对渲染器断言，不涉及时钟，也不比对带日期的请求历史。

## 三、判据与佐证边界

- 结论是「无处可对齐」而不是「已实现」：本条目没有代码产出。
- 佐证来自读码，不是运行期证据：`grep SetClock` 覆盖 appserver 的 router 级用例，`<current_date>` 的期望值
  全部来自注入的固定值或脚本化 provider。未做的是「全仓逐用例审计」——若将来新增按默认时钟重放多轮历史并断言整段
  请求历史的 Go 用例，那一条需要同样用 `SetClock` 钉住日期（这也是本条留给后续的检查点）。

## 四、残余

- 若 Go 侧后续新增「多轮历史逐字节相等」类集成用例，必须走 `Router.SetClock`/`SetTimeProvider`；
  目前没有这样的用例，故不预先加脚手架。
