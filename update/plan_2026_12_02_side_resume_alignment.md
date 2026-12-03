# `/side` and `/resume` Rust alignment

## Frozen run manifest

- Date: 2026-12-02 (Asia/Hong_Kong)
- Platform: Windows
- Go start commit: `5787c01899f318bebd063b096b6000ecbae1860f`
- Rust observed commit: `eb79af452e3e831d7ffbbcb9acb98e139a338e61`
- Repository baseline: intentionally unchanged; the observed Rust checkout is ahead of the frozen parity baseline and is recorded as baseline drift rather than silently accepted.
- External model/API calls: none; all verification is token-free.

## First divergence and fixes

1. The embedded Go TUI recreated its state runtime/router for navigation and side-fork operations. It now owns one backend for the TUI lifetime, matching Rust `AppServerSession` ownership.
2. Local `/resume` read and unmarshaled flat per-thread JSON. It now obtains exact thread metadata plus bounded turns/items pages from `state_5.sqlite` and `thread_history_1.sqlite`; flat JSON remains a legacy-only fallback.
3. Local `/side` read the complete parent snapshot and `thread/fork` hydrated the complete rollout before preparing a physical history reference. Paginated forks now use exact state metadata plus `PreparePaginatedFork`; a malformed unindexed rollout tail regression proves no whole-rollout hydration occurs.
4. Optional MCP startup used the blocking inventory path and could leave the TUI startup round active after the grace window. The embedded path now uses Rust's optional grace, emits `MCPStartupFinishAfterLagMsg`, and the inventory aggregator has a configured hard startup deadline.

## Static contracts

- `embedded-app-server-session-lifetime`
- `embedded-mcp-startup-bounded-convergence`
- `paginated-local-resume-history`
- `paginated-side-fork-metadata-only`

These contracts are registered in `parity/contracts/manifest.json` and mapped to token-free regression tests.

## Verification

- `go vet ./...`: pass.
- `go test ./mcp ./session ./state -count=1`: pass (`mcp` 41.151s, `session` 9.787s, `state` 115.892s).
- Focused `/side`, `/resume`, MCP convergence, state lookup, and bounded metadata contracts across `app`, `appserver`, `mcp`, `session`, and `state`: pass.
- `TestAlignmentRustContractOraclePathsExist`: pass against Rust checkout `eb79af452e3e831d7ffbbcb9acb98e139a338e61`.
- L3 Windows ConPTY differential gate `TestSystemCodexSideResumeParityWithConPTY`: pass (37.402s). It runs the installed Rust `codex.exe` 0.172.0 and the packaged Go `codex.exe` 1.1.3 from `%TEMP%\codex-go-side-package\bin\codex.exe` with isolated homes, resumes the same rollout-only paginated fixture, and verifies both enter a side conversation. The Go leg exercises the actual `/resume` picker and `/side` command; the Rust vendor-binary leg uses its equivalent public `resume <thread-id>` entry point because the npm launcher normally owns the process restart requested by Rust `/resume`.
- Full `app` suite: the side/resume tests pass; one pre-existing remote-turn fixture fails because the runtime now supplies the Default collaboration-mode developer instructions while the fixture expects no collaboration payload.
- Full `appserver` suite: two unrelated existing/environment-sensitive failures remain (`TestTurnStartCapturesLocalAttachmentsBeforeAdmissionLikeRust` TempDir cleanup race and `TestRuntimeAgentControllerEmitsSubagentInitializationAnalyticsLikeRust` fixed client-metadata expectation).
- Full parity snapshot gate reports the recorded upstream drift (Rust TUI snapshots 1588 vs frozen 1578); the frozen baseline was not silently changed.

## Follow-up: paginated remote resume

The remote TUI backend now matches Rust's bounded app-server resume contract.
`interactiveRemoteResumeSessionHandlerWithHistory` reads the thread metadata,
detects `ThreadHistoryPaginated`, resumes with `excludeTurns`, hydrates the
bounded five-turn / one-hundred-item window through `thread/turns/list` and
`thread/items/list`, and returns `HasOlderHistory`/`OlderHistoryCursor`.
`interactiveRemoteOlderHistoryLoaderWithRegistry` pages older items through the
same per-thread registry state. Contract `paginated-remote-resume-history` is
registered in `parity/contracts/manifest.json` and maps to
`TestInteractiveRemoteResumePagesPaginatedHistoryLikeRust`.

### Remote verification

- `go test ./app` focused paginated-resume and history regressions: pass.
- `go vet ./app`: pass.