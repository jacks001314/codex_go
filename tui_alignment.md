# TUI differential alignment (tuialign lane)

Running record for the skill in `.agents/skills/tui/SKILL.md`: drive the Rust
and Go Codex CLIs through the same real terminal scenarios, capture screen,
protocol and workspace evidence, then close the Go-side differences.

## Harness

The harness lives outside the tracked tree in `.tmp-tui-align/` (untracked):

| File | Role |
|---|---|
| `run_diff.py` | one scenario: isolated `CODEX_HOME` + workspace, scripted mock Responses API, ConPTY driver, screen/protocol/workspace/rollout diff |
| `run_all.py` | the default suite (`startup`, `slash-help`, `slash-status`, `prompt-basic`, `tool-call`, `interrupt`, `approval`, `provider-failure`) |
| `analyze.py` | per-run drill-down: request kinds, header deltas, tool-shape deltas |
| `mock_model.py` | deterministic Responses API mock (scripted answers, JSONL request log) |
| `godriver/tuidriver.exe` | Go ConPTY driver that steers the TUI by what the emulated screen shows |

```powershell
cd D:\qax\reagent\dev\codex_go\.tmp-tui-align
python run_diff.py --scenario scenarios/prompt-basic.json --tag <tag> --impls rust,go
python run_all.py --tag <tag>
python analyze.py --tag <tag> --scenarios prompt-basic,tool-call
```

Rust binary: `..\git\codex\codex-rs\target\release\codex.exe` (build once).
Go binary: `bin\codex.exe` (`powershell -File scripts\build.ps1` after every
change).

## How to read the results

- **Protocol requests**, **workspace side effects** and **rollout event
  sequences** are the alignment targets; they are normalised before diffing.
- **Screens are not byte-for-byte gates**: Go's TUI is its own implementation
  (different startup box, status row and composer), so screenshots steer
  scenarios and catch behavioural regressions. The alternate-screen
  owned-transcript behavior described as missing in the historical
  `update/plan_2026_09_20.md` has since landed across the app, Tea model and
  chat-widget packages; parity is judged by terminal lifecycle and interaction
  behavior rather than identical module names or pixels.
- IDs, run paths, versions and timestamps differ between the two runs by
  construction; `analyze.py` prints them so real header/field deltas stay
  visible.

## Landed in this session (2026-09-20, tags `H1`-`H4`)

Baseline before the session: Go's TUI lane sent `originator: codex_cli_rs`,
flattened `multi_agent_v1__*` function tools and always advertised
`apply_patch`, `update_plan` and `get_context_remaining`.

1. **TUI identity/originator** - Rust's embedded app server registers the TUI
   connection as `codex-tui` and `initialize_processor.rs` turns that name into
   the process originator (`client_name: "codex-tui"`, `tui/src/lib.rs`), so
   every TUI model request carries `originator: codex-tui`. Go's TUI drives its
   turns through the exec runner, which resolved the originator to the CLI
   default, so the TUI now stamps the identity per request:
   `exec.Request.Originator` + `execAgentOriginator` precedence
   (`CODEX_INTERNAL_ORIGINATOR_OVERRIDE` > request identity > `codex_cli_rs`),
   set in `runInteractiveTurn` (`app/interactive.go`). Verified: `H1` go
   `originator=codex_cli_rs` vs rust `codex-tui` -> `H2`/`H3` both
   `originator=codex-tui`. Tests: `TestExecAgentOriginatorPrefersRequestIdentity`,
   `TestRunAttributesEmbeddedTUIOriginatorLikeRust`.
2. **`multi_agent_v1` namespace** - Rust publishes the V1 family as one
   `ToolSpec::Namespace` (`core/src/tools/handlers/multi_agents_spec.rs`,
   description "Tools for spawning and managing sub-agents."), while Go sent
   five flattened `multi_agent_v1__*` functions. `isResponsesNamespaceTool` now
   groups the namespace and the V1 member specs carry the namespace
   description (`model/responses_tools.go`, `agent/tools.go`). Verified: both
   implementations now send `namespace multi_agent_v1 ->
   [close_agent, resume_agent, send_input, spawn_agent, wait_agent]`.
   Tests: `TestResponsesMultiAgentV1ToolsUseNamespaceLikeRust`,
   `TestMultiAgentV1ToolContractMatchesRust`.
3. **Utility tool gating** - Rust registers `update_plan` only when
   `[tools.update_plan].enabled` is set (`config/mod.rs
   resolve_update_plan_enabled`, default **false**) and `get_context_remaining`
   only with the `token_budget` feature (`core/src/tools/spec_plan.rs`). Only
   the app-server router applied those gates; the exec runner the TUI uses did
   not, so the TUI advertised both. `toolRouterForRequest` now applies them from
   the effective config, and `turn.ToolRegistryOptions` /
   `tool.CoreHandlerOptions` gained `DisableGetContextRemaining` (mirrored in
   `runtime_router.go`). Verified: `H1` go tool list had 16 entries ->
   `H3` 10, matching rust modulo `apply_patch`.
   Tests: `TestToolRouterGatesUtilityToolsFromConfigLikeRust`,
   `TestBuildToolRegistryHonorsToolDisableOptions`.
4. **`apply_patch` gating (TUI/exec lane only)** - Rust registers `apply_patch`
   only when the resolved model metadata declares an apply-patch tool type
   (`spec_plan.rs`: `model_info.apply_patch_tool_type.is_some()`); models with
   no metadata (`mock-model`, `gpt-5`) fall back to shell patches. The exec
   lane now applies the same gate. Verified: `H3` go tool list no longer
   contains `custom apply_patch`; rust/go tool names are identical.

### Verification

- `gofmt` clean on every touched file.
- `go test ./exec/ ./turn/ ./model/ ./agent/ ./tool/ ./parity/ ./app/ ./appserver/ -count=1`
  green (one `tool` flake: `TestUnifiedExecRecoversDisconnectedExecServerSessionLikeRust`
  fails only when packages run concurrently and passes alone; unrelated to this
  change).
- Differential after each landing (tags `H1`, `H2`, `H3`) and the full default
  suite at `H4`: `startup`, `slash-help`, `slash-status` now report
  `requests match`; `prompt-basic` is down to the two open items below.

## Landed in this session (2026-11-24, tags `fix1`/`fix2`)

Provider under test: `qax` (Responses wire, `deepseek-v4-flash`), driven by
`tui_harness.py` with a logging proxy in front so both CLIs talk to the same
endpoint.

1. **Hidden structured title turn sends `tools: []`.** Rust starts the title
   turn with an empty allowlist (`temporary_structured_request`), so the request
   carries `"tools": []`. Go advertised `request_user_input`, `exec_command`
   and `shell_command` on that turn. The allowlist now travels
   `exec.Request.AllowedTools` -> `turn.RuntimeOptions.AllowedTools` and is
   applied to the finalized model-visible specs
   (`turn.filterAllowedToolSpecs`), which is the stage where direct-mode
   promotion re-exposes `exec_command`. Hosted tools (`web_search`,
   `image_generation`) are filtered and `DisableHostedImageGeneration` follows
   the allowlist. `app/recap.go` passes `AllowedTools: &[]string{}`.
   Tests: `TestRunResponsesRequestHonorsAllowedToolsLikeRust`.
2. **`tools` is always serialized on the Responses API.**
   `responsesAgentRequest.Tools` is now `*[]any`; the Responses path always
   emits the field (empty allowlist -> `tools: []`), while a Responses Lite
   window omits it once no hosted tool remains, matching Rust's
   `Option<ResponsesApiTools>`.
3. **Additional instructions are a developer message, not the base prompt.**
   `exec.baseInstructionsForRequest` falls back to `model.BaseInstructions`
   when config has none, and `AdditionalInstructions` is prepended as its own
   developer input item, matching Rust's base / additional / permissions /
   environment / user order. Tests:
   `TestRunIncludesAdditionalInstructionsAndInputItems`.
4. **Model picker accepts provider bearer tokens.** The interactive model list
   source no longer requires a resolved account credential when the provider
   carries its own auth (`experimental_bearer_token`); `/model` now shows the
   picker instead of "Could not load models". Tests:
   `TestInteractiveModelListSourceAcceptsProviderBearerTokenWithoutAccountAuthLikeRust`.

### Verification

- `go test ./exec ./turn ./model -count=1` green; targeted `./app` tests green
  (`TestInteractiveLocalGoalCallbacksMaterializeOversizedObjective` fails on an
  unrelated goal-draft editing path).
- `scripts\build.ps1` rebuilt `bin\codex.exe` (codex-cli 1.1.1).
- `tui_harness.py --scenario prompt-basic --scenario slash-model --tag fix2`
  and `--scenario prompt-basic --scenario slash-status --tag fix3`:
  the title request no longer differs on tools (`slash-status` reports 0
  differences). `prompt-basic` keeps 9: main-turn `request-tools`,
  `request-input_types`, `user-agent` and `x-codex-turn-metadata` on both
  requests, SSE `event_types` (reasoning delta segmentation) and
  `rollout-events`. `slash-model` keeps 1: `request-count`.

### New findings from `fix2`

- **Main-turn tool surface** - Rust advertises `mcp__codex_tui` and
  `mcp__node_repl` (TUI built-in MCP servers) plus `multi_agent_v1`; Go
  advertises `skills__list`/`skills__read` and `tool_search` instead. Go
  exposes skills twice (instructions plus an in-process skills MCP server) and
  Rust has no such tools in this configuration.
- **Input item grouping** - Rust folds `<permissions instructions>` into one of
  its four developer/user context items; Go emits a fifth, standalone developer
  item. Content already matches (read-only, approval never).
- **`slash-model` refetches the catalog** - opening the picker in Go issues
  `GET /v1/models?client_version=0.0.0` (65 KB) through the proxy; Rust shows
  the app-server catalog and sends no request. The Go picker should prefer the
  cached catalog and refresh only when the cache policy requires it.

## Open items

### 2026-11-27 live verification (`gpt-5.6-sol`, provider `hlp`)

- `gpt56sol-model-fix2`: Rust and Go `/model` both issue zero network requests;
  the picker now reuses its startup/provider cache and reports zero differences.
- `gpt56sol-prompt-live2`: both implementations issue two authenticated HTTPS
  Responses requests with status 200. This proves the hidden automatic title
  turn is present in Go; the earlier missing-title finding below was stale.
- `gpt56sol-prompt-ua2`: both title and main requests now use the Rust-shaped
  TUI user agent. The versions intentionally identify their own binaries:
  Rust `codex-tui/0.172.0 ... (codex-tui; 0.172.0)`, Go
  `codex-tui/1.1.1 ... (codex-tui; 1.1.1)`. The title request originally kept
  the Go transport default because it is a separate temporary exec request;
  `app/recap.go` now stamps the same TUI identity there as the main turn.
- Remaining input grouping differs: Rust sends `additional_tools` plus six
  messages on both requests; Go sent four/five in the stable live run. The
  later UA verification hit an upstream 502 on the Go main request, so its
  event/rollout deltas are transport noise and are not treated as client bugs.
- `gpt56sol-input-aligned`: the exec/TUI lane now emits the V2 root usage hint
  and `<multi_agent_mode>` as independent developer messages, rather than
  folding the root hint into base instructions and omitting the mode. Skills
  and permissions are combined into the same adjacent developer message as
  Rust. Both the main turn and hidden title turn now have the identical
  seven-item shape: `additional_tools`, base, skills/permissions (permissions
  only for the title), root role, mode, environment, user prompt. The harness
  now classifies concurrent requests by semantic kind before comparing them,
  because title generation may reach the logging proxy before or after the main
  turn. `request-input_types` is fully closed.
- `gpt56sol-metadata1`: Go now emits Rust-shaped TUI turn metadata for the
  fields that do not require a Git scan: bare UUIDv7 turn IDs, `/root`, window,
  context-window and root-turn identities, sandbox labels, history
  initialization, start time, analytics and auto-review state. The live key set
  now differs only by Rust's main-turn `workspaces` snapshot. The same run
  exposed two host details that are now fixed: hidden title turns omit
  `turn_trigger`, while an embedded main TUI turn remains
  `history_initialization: new` even though Go internally uses its resume path.
- `gpt56sol-workspaces1`: the main Go request now matches Rust's workspace
  snapshot exactly for the live repository: native Windows repo-root key,
  sanitized `origin`, HEAD commit, and `has_changes: true`. Collection reuses
  the existing bounded Git discovery, remote, independent HEAD, and shared
  porcelain-v2 status probes, rejecting a status whose observed HEAD conflicts
  with the independent lookup. Hidden title turns intentionally skip the Git
  scan and now explicitly omit `turn_trigger`, matching Rust's temporary system
  thread semantics.
- `gpt56sol-multiturn1`: after folding transport retries by semantic request,
  both implementations have exactly three requests (hidden title, turn one,
  turn two). Rust made 18 attempts while the provider returned 401 and Go made
  3. Rust's second-turn first attempt omitted the still-pending asynchronous Git
  snapshot, but its five retries carried the same `workspaces` value as Go; the
  harness now compares the set of retry variants instead of treating the first
  attempt as the whole semantic request. Request contracts are fully aligned;
  only rollout events differ.
- `gpt56sol-expanded1`: `interrupt` and `file-effect` each produced two semantic
  requests on both implementations, with Rust retrying seven times and Go twice.
  The local recording proxy received upstream 401 responses, so no file tool ran
  and the apparent interrupt screen difference is timing (Rust was reconnecting
  when Esc arrived; Go had already displayed the error), not alignment evidence.
- `gpt56sol-rollout-mode2`: embedded TUI bootstrap threads now explicitly use
  paginated history. Previously the bootstrap app-server reserved a legacy
  placeholder before exec ran, so Go persisted `event_msg:user_message`; the
  rebuilt binary now writes Rust's `response_item:message` plus
  `event_msg:item_completed(UserMessage)` pair. The fallback in exec also treats
  a mode-less, history-less reserved record as new while preserving true legacy
  imports and invalid-mode fallback behavior.
- `gpt56sol-turn-context1`: the rebuilt Go TUI now persists a real
  `turn_context` before the user's `response_item`. The live record carries the
  Rust fields for turn/root IDs, an observed empty disabled-plugin selection,
  cwd, effective approval policy/reviewer, permission and legacy sandbox
  profiles, `gpt-5.6-sol` plus comp hash `3000`, Default collaboration mode,
  multi-agent `v2`, `realtime_active: false`, effort `medium`, and the legacy
  `summary: none` placeholder. The same run confirmed `thread_settings_applied`
  and `task_started` still precede it. Follow-up tightening removed Go's
  non-Rust `active_permission_profile` for this unnamed TUI profile, filled the
  Default mode developer instructions, and made permission-path JSON use Rust's
  tagged-union shape without inactive empty fields.
- Startup response-item persistence now observes the fully prepared Responses
  request rather than rebuilding its prefix in exec. The first request's exact
  `additional_tools` catalog and developer messages are appended after
  `task_started`, before `turn_context` and the accepted user input; the
  developer/tool declaration items stay response-only and therefore do not
  synthesize display `item_completed` events. A focused HTTP integration test
  compares the persisted prefix directly with the provider request input.
- `gpt56sol-startup-rollout1`: the rebuilt `gpt-5.6-sol`/`hlp` Go TUI wrote
  `session_meta`, `task_started`, five startup `response_item`s
  (`additional_tools` plus four developer messages), `turn_context`,
  `thread_settings_applied`, then the user `response_item` and its sole
  `item_completed` display event. This closes the startup-prefix omission with
  live transcript evidence.
- Exec/TUI now writes one Rust-shaped `token_usage_record` for every completed
  model response after its response/session items and before `task_complete`.
  `usage` contains that response, `turn_token_usage` accumulates responses in
  the active turn, and `thread_token_usage` continues the restored thread
  baseline. The HTTP rollout integration test checks the real persistence call
  path; a two-response test checks every usage dimension, attribution field,
  cumulative value, and ordering. Each record is followed by a Rust-shaped
  `token_count` carrying accumulated/last usage, reasoning accounting, context
  window and the latest response rate-limit snapshot; the final count directly
  precedes `task_complete`. `world_state` remains open.
- `gpt56sol-token-usage1`: the rebuilt Go TUI completed the real
  `gpt-5.6-sol`/`hlp` prompt scenario and emitted both expected requests. The
  provider returned 401 for both requests, so no completed response usage was
  available; the run is retained as startup/error-path evidence, while the
  local Responses HTTP integration test is the functional usage evidence.
- Initial `world_state` persistence is now present on fresh exec/TUI threads.
  The checkpoint follows the exact startup response items and immediately
  precedes `turn_context`; resumed turns do not repeat the full checkpoint.
  It records Rust-shaped typed snapshots for the model, permissions,
  collaboration and multi-agent modes, environment, skills, plugins, deferred
  tools, top-level tool hashes, and the remaining static sections. The startup
  HTTP integration test asserts the section set, ordering, model/environment/
  permission structure, and the one-checkpoint resume invariant.
- `gpt56sol-world-state2`: after rebuilding, a real Go-only
  `gpt-5.6-sol`/`hlp` prompt run wrote five startup response items on lines 3-7,
  the full `world_state` on line 8, `turn_context` on line 9, and the user item
  on line 11. The structured `host_skills.body` begins with `\n## Skills\n`
  and no longer includes the `<skills_instructions>` markers; the prompt still
  retains those markers. The run also confirms `skills` is exactly
  `{\"includeInstructions\":true}` and the no-plugin snapshot is exactly
  `{\"catalog\":false}`. Both real provider calls returned 401, so this is
  rollout/error-path evidence rather than a successful model-response run.
- `gpt56sol-world-state5`: environment snapshot time is now derived from the
  same local clock the model-visible `<environment_context>` uses instead of
  the UTC-normalized rollout timestamp. The shared timezone resolver maps the
  Windows timezone ID plus the user's home region to an IANA name, so the real
  Windows/Hong Kong run records `current_date: 2026-11-28` and
  `timezone: Asia/Hong_Kong`, matching the Rust capture. Intermediate runs
  (`world-state3`/`world-state4`) proved the two independent bugs: the former
  fixed the date but exposed Go's generic `Local` name, and the latter resolved
  the Windows zone only to the broad `Asia/Shanghai` default before regional
  disambiguation was added. The final run retained the line-8 world-state /
  line-9 turn-context order and both provider requests returned 401.
- `gpt56sol-world-state7`: collaboration-mode prompt bytes and the world-state
  fingerprint now share the same untrimmed template. Go previously removed the
  template's final newline, producing `f6a6d5...`, and in the ordinary Default
  TUI path could snapshot guidance that was absent from the request. The rebuilt
  TUI now persists and sends the exact 1,329-byte
  `<collaboration_mode># Collaboration Mode: Default...\n</collaboration_mode>`
  fragment and records `instructions: 196577151ae691aee6e4add4dd0a75a5693c07da`,
  exactly matching the Rust capture. The environment snapshot remains aligned
  at `2026-11-28` / `Asia/Hong_Kong`; both provider requests returned 401.
- `gpt56sol-world-state8`: exec now uses the shared Rust-shaped filesystem
  renderer for both the startup `<environment_context>` and the persisted
  environment world-state snapshot. The real read-only TUI run renders
  `<permission_profile type="managed"><file_system type="restricted">` with
  `<entry access="read"><special>:root</special></entry>` in both locations,
  replacing Go's legacy `type="read-only" network="restricted"` shorthand.
  The filesystem structure matches the Rust multi-turn capture modulo the
  scenario workspace root; the line-8 checkpoint still records
  `2026-11-28` / `Asia/Hong_Kong` and collaboration hash
  `196577151ae691aee6e4add4dd0a75a5693c07da`. Both provider requests returned
  401, so this remains startup/rollout evidence rather than a successful model
  response.
- `gpt56sol-world-state10`: the embedded TUI now injects Rust's bundled generic
  plugin guidance whenever its local plugin catalog or plugin-owned skills
  expose capabilities and the selected model enables plugin usage
  instructions. The hidden title request correctly has no plugin fragment;
  the main `gpt-5.6-sol` request has exactly one developer
  `<plugins_instructions>` fragment. The line-8 world-state checkpoint records
  `{"catalog":false,"instructions":"d3f660b06d428f262fffddce3d2b11f390d8b1da"}`,
  exactly matching the Rust capture's JSON-string fingerprint. Collaboration
  hash `196577151ae691aee6e4add4dd0a75a5693c07da`, local date and timezone remain
  aligned. Both provider requests returned 401.
- `gpt56sol-settings1`: every non-ephemeral Go turn now persists a complete,
  thread-owned `thread_settings_applied` snapshot instead of limiting the event
  to explicit CLI approval overrides. The real two-turn `gpt-5.6-sol`/`hlp`
  run wrote exactly two snapshots, each with Rust's observed model/provider,
  `service_tier: default`, effective and requested reviewer, canonical managed
  permission profile, cwd/runtime root, `reasoning_effort: medium`, complete
  Default collaboration mode, and `disabled_plugin_ids: []`. The provider
  returned 401, but persistence occurs before sampling and is therefore fully
  observable. Go writes each live-turn snapshot between `turn_context` and the
  accepted user item. Rust's first turn has the same local placement; its
  second snapshot is additionally committed at the resume boundary before the
  next `task_started`, so that cross-process resume ordering remains a separate
  lifecycle difference rather than a snapshot-content gap.
- `gpt56sol-settings-order2`: the remaining settings lifecycle difference is
  closed. A reserved empty embedded-TUI thread is still treated as fresh, so
  turn one keeps Rust's `task_started -> turn_context -> settings -> user`
  order. A resume with durable items or turn snapshots commits its effective
  settings at the resume boundary, giving Rust's second-turn
  `settings -> task_started -> turn_context -> user` order without writing a
  duplicate snapshot later in the turn. The rebuilt real multi-turn run has
  those exact landmarks on lines 2/9/10/11 and 15/16/25/26 respectively, with
  two complete snapshots and three semantic provider requests. The provider
  still returned 401, which does not affect this pre-sampling persistence path.
- `gpt56sol-startup-once2`: startup conversation persistence now matches the
  Rust multi-turn rollout rather than replaying the prepared request prefix on
  every turn. A fresh or reserved-empty TUI thread records the five initial
  developer/tool items plus the model-visible `<environment_context>` user
  item exactly once; the environment item is response-only and therefore does
  not synthesize an `item_completed` UI event. A resume with durable history
  records no startup prefix. The rebuilt real run now has the same Rust-shaped
  sequence through both user turns: lines 2-13 are task/startup/environment/
  world-state/turn-context/settings/user/item-completed, and lines 16-20 are
  settings/task-started/turn-context/user/item-completed. The only additional
  lines are Go's provider-error events because `hlp` returned 401.
- `gpt56sol-model-instructions2` plus the same-day Rust capture
  `gpt56sol-model-instructions-rust-current`: the embedded Go exec path now
  resolves fallback instructions from the selected `ModelInfo` instead of the
  generic `model/prompt.md`. For `gpt-5.6-sol`, the real main-turn developer
  item is byte-identical to Rust's model-catalog template: 17,730 bytes and
  SHA-256 `A91357A1CD2727A0BE06D461248D6E3A7274746E38108F548A3ADF2CC2430415`.
  Responses Lite and standard Responses preparation now use whitespace only
  to test emptiness and preserve the non-empty template verbatim, including
  its trailing newline and therefore its stable item ID input. Explicit
  `instructions` / `model_instructions_file` overrides and review instructions
  retain their precedence. The next payload-level target is the independent
  dynamic developer-context composition: current Rust orders skills,
  permissions, collaboration, plugins, and tool guidance, while embedded Go
  currently orders collaboration, skills, plugins, and permissions.
- `gpt56sol-context-order1`: the dynamic developer context is structured again
  instead of being pre-concatenated by the embedded TUI. Exec now assembles the
  real request in Rust world-state order—caller developer policy, skills,
  permissions, collaboration mode, plugin guidance, then deferred tools—and
  appends the deferred namespace fragment only after the turn tool router has
  been built. The rebuilt `gpt-5.6-sol` main request has marker offsets in that
  exact order (`0`, `6588`, `6929`, `8257`, `9271`), retains the byte-identical
  base-instruction and plugin fragments, and keeps environment context after
  the single merged developer item. Permissions and collaboration text match
  Rust after CRLF/LF normalization; Rust's Windows resource literals retain
  CRLF while Go source literals use LF. The later node-repl work below closes
  the tool-surface prerequisite that this capture originally exposed.
- `gpt56sol-rust-mcp-current` / `gpt56sol-go-mcp-status12`: current same-host,
  same-argument `/mcp verbose` captures now agree on the process-owned MCP
  inventory despite `-c mcp_servers={}` and a harness `CODEX_HOME`: callable
  `codex_tui` has the same 12 tools, `cua_repl` remains visible but disabled,
  and `node_repl` connects with `js`, `js_add_node_module_dir`, `js_reset`, and
  the hidden cleanup tool `turn_ended`. The Go embedded TUI now hosts the full
  dynamic task-tool server, executes its calls through the local app-server
  runtime, restores only the host computer-use registrations after a thread
  override, preserves disabled and detailed inventory fields through TUI state
  cloning, and applies configured MCP tool filters on live publication.
  `.tmp-tui-align/node_repl_probe.exe` then called the real Go MCP runtime's
  `node_repl.js`; it exited 0 with `NODE_REPL_OK`, `isError: false`, and a zero
  millisecond execution duration. Focused tests, `go vet ./...`, changed-file
  `gofmt -l`, `git diff --check`, and the required `scripts/build.ps1` passed.
  `go test ./app ./mcp ./tui/tea -count=1` passed `app` and `tui/tea`; its only
  `mcp` failure was the concurrent timing test
  `TestAppsStartupHTTPWaitInitializesIndependentClient`, which passed when
  immediately rerun alone.
- `gpt56sol-node-repl-description1`: `RuntimeToolsFromStatuses` now projects
  Rust's exact process-owned `node_repl` namespace instructions onto every
  published tool. After rebuilding, the real two-turn Go TUI main request and
  the current Rust reference both render `mcp__codex_tui` followed by
  `mcp__node_repl` with the same `js`/`js_reset`/`js_add_node_module_dir`
  guidance. Their complete `<tools>...</tools>` fragments are byte-identical
  with SHA-256
  `378410724d0727740b832ee7f25df0de640b60c56ce556314aa5286acab2d222`.
- `gpt56sol-permission-prefix1`: exec/TUI now loads the session exec policy
  once and shares it between permission-prompt construction, shell validation,
  and the initial permissions world-state. The instruction fingerprint is
  deliberately built without approved prefixes, while the adjacent
  `approved_command_prefixes` snapshot retains the canonical current set,
  matching Rust's `PermissionsState`. In the rebuilt real TUI capture, Go and
  Rust have the same `fed2f53df24dd05a217b734cf7ad9abefa7cc6a2`
  instruction hash and the same ordered set of all 43 approved prefixes; their
  complete permissions snapshots compare equal. The live `never` policy omits
  the prefixes from both model prompts as intended, while an on-request HTTP
  integration regression pins that the approved-prefix section is visible.
- `gpt56sol-skills-context3`: embedded TUI skill discovery now includes enabled
  plugin skill roots, preserves plugin identity and namespace, uses complete
  skill descriptions, and follows the effective model's
  `include_skills_usage_instructions` gate. Config-only enabled plugin entries
  are enriched from their configured marketplace, with installed active cache
  roots preferred. The resulting stable root order matches Rust (`r0` system,
  `r1` primary runtime marketplace, `r2` spreadsheets, `r3` repository). In
  the rebuilt two-turn real Go TUI capture, both main requests contain the same
  5,668-byte complete `<skills_instructions>` fragment. Its SHA-256 is
  `05787bc30ab0bcf9a870b643339faca1e1b2302bda761eb43a58a9d84bbbe333`,
  byte-for-byte equal to the current Rust reference. Together with the prior
  captures, all complete contextual fragments compared in this lane now match:
  permissions, collaboration, plugins, tools, and skills.

1. **`apply_patch` gating is closed in both lanes** - app-server now resolves
   the selected catalog model and sets `EnableApplyPatch` only when
   `apply_patch_tool_type` is present, exactly like Rust's `spec_plan.rs`.
   Unknown models omit the tool, while bundled capable models retain it. The
   three analytics fixtures now use `gpt-5.5`, a bundled freeform-patch model,
   mirroring Rust's explicit model-fixture metadata. The dedicated catalog
   gate, step-model gate, and all three analytics regressions pass together.
2. **`x-codex-turn-metadata` closed for main TUI turns** - the live main-turn
   key set and workspace value now match Rust. Hidden Rust title retries may
   inherit the asynchronously completed workspace snapshot, while Go's isolated
   temporary title thread consistently omits it; this is a timing/lifetime
   difference, not a main-turn protocol gap. The differential harness also
   treats a workspace field that is absent on only one side as pending Git
   enrichment: Rust publishes repository discovery, HEAD/remotes and the
   admission-gated status scan incrementally, so a first request may contain a
   valid prefix of the eventual snapshot. Repository roots and every field
   observed by both sides remain strict, and focused harness tests reject HEAD
   or non-workspace metadata drift.
3. **Rollout transcript lane** - fresh embedded TUI threads now use paginated
   history, closing the user-message `response_item` / `item_completed` shape,
   and real per-turn `turn_context` persistence is present before that input.
   Go now persists the exact initial startup response items and a full initial
   `world_state` before `turn_context`, and persists per-response
   `token_usage_record` lines with
   cumulative turn/thread usage plus matching `token_count` events before
   `task_complete`. Complete `thread_settings_applied` content and fresh/resume
   placement are now closed for every live turn. The current initial
   permissions snapshot, including its approved command prefixes, is also
   value-level aligned. Later turns now recompute the complete snapshot, store
   it as the session baseline, and persist an RFC 7386 `full:false` merge patch
   before the matching `turn_context` when anything changed; an unchanged
   snapshot emits no patch. A real rebuilt `gpt-5.6-sol` / `hlp` run is stored
   under `gpt56sol-world-state-patch1`; the local proxy captured the title and
   main request before the provider returned 401, so the deterministic
   two-turn model-switch integration test supplies the patch/order proof. This
   closes the incremental world-state persistence gap.
4. **Alternate-screen owned transcript is behaviorally closed** - the old
   `update/plan_2026_09_20.md` inventory is a historical snapshot, not the
   current implementation state. Go's projection is distributed across
   `app/interactive_resume_items.go`, `app/transcript_preview.go`,
   `app/transcript_export.go`, `tui/tea/history_pagination.go`,
   `tui/tea/session_transcript.go` and the `tui/chatwidget/transcript*` family;
   it covers paginated hydration, grouped activities, fullscreen browsing,
   follow/scroll, find, selection/copy, pinned prompt headers, export and the
   resume transcript. Terminal ownership is resolved from
   `tui.fullscreen_transcript`, `tui.alternate_screen`, terminal identity and
   `--no-alt-screen` in `app/interactive.go`. In the real ConPTY comparison
   `gpt56sol-owned-screen3`, default `gpt-5.6-sol` / `hlp` startup and a normal
   Ctrl+C exit produced one `1049h` and one `1049l` in both Rust and Go, one
   `1003h`/`1003l`, balanced bracketed-paste enable/disable, and the same
   alternate-scroll disable policy; both were ready, exited cleanly, made zero
   model requests and the normalized comparison reported zero differences.
   Rust writes SGR mouse mode twice while Go writes it once, an idempotent ANSI
   emission difference with the same resulting mode. The small
   `tui/thread_transcript.go` data type is therefore not evidence of a missing
   lane and does not gate rollout alignment.
5. **Provider-failure and command approval are closed** -
   the old claim that Rust sent zero provider-failure requests was a stale
   harness result. `gpt56sol-provider-failure2` waits for unauthorized recovery
   to settle: Rust and Go both make two semantic requests (title + main turn)
   and display the same terminal 401. It exposed one real rollout delta: Rust
   embeds the message and
   `http_connection_failed { http_status_code: 401 }` classification in the
   terminal `task_complete`, while Go wrote a standalone `error` followed by an
   error-less `task_complete`. `persistFailedSession` now stores the
   classification in session metadata and emits one structured
   `task_complete.error`; `gpt56sol-provider-failure3` reports zero normalized
   differences after rebuilding. Rust's twelve HTTP attempts versus Go's two
   records are auth-recovery strategy attempts folded into those same two
   semantic requests. The deterministic approval rerun now uses a valid
   `custom_tool_call` for the code-mode `exec` cell and waits for each CLI's
   real command-approval heading before sending `y`. In
   `gpt56sol-approval9`, both Rust and Go showed the approval, ran
   `Write-Output APPROVAL_TOOL_OK`, displayed the same output, completed with
   `APPROVAL_DONE`, made three HTTP attempts representing the same two semantic
   requests, and reported zero normalized differences. The run also exposed
   and closed a rollout projection bug: Go had persisted the outer code-mode
   `exec` as a `DynamicToolCall` lifecycle item. It now keeps that outer
   `custom_tool_call`/`custom_tool_call_output` response-only and persists the
   nested unified-exec command as a completed `CommandExecution`, matching
   Rust. The approval comparison treats Rust's streaming write order and Go's
   batch commit order as non-contractual while still requiring the call/output,
   user/command/agent completions, both token-count records and task_complete.
   `gpt56sol-approval-deny22` adds the opposite terminal path: the harness waits
   for the same real approval menu and sends Esc, Rust's
   `ReviewDecision::Abort`. Both implementations make two semantic requests,
   compare with zero normalized differences, persist the completed
   `custom_tool_call`, an aborted `custom_tool_call_output`, one token count and
   `turn_aborted`, and omit `task_complete`. Go now preserves context
   cancellation across the remote code-mode host, returns the partial completed
   response from the agent loop, persists it before the interruption boundary,
   and does not publish cancellation as `error`/`turn.failed`. The rebuilt TUI
   therefore shows Rust's neutral `Conversation interrupted` notice instead of
   `context canceled`. Approval resolution now carries the originating call,
   user-facing command, and `ReviewDecision::Abort` into the TUI. The model
   resolves the visible nested command by its activity identity, replaces that
   exact row with `You canceled the request to run Write-Output
   APPROVAL_TOOL_OK`, and suppresses late started/completed command lifecycle
   events for the same decision. The final Go and Rust screens now contain the
   same cancellation row and neutral interruption notice; Go no longer renders
   `Exited (status 1)` or `Approval denied before running command.` The run
   still makes two semantic requests/two attempts per implementation and
   reports zero normalized differences.
6. **Failed-turn multi-turn startup replay is closed** - the dynamic
   `gpt56sol-dynamic-matrix1` run exposed a Responses Lite resume bug after a
   provider 401: Go replayed the failed turn's dynamic developer/environment
   startup context, then appended a complete new startup prefix, producing 12
   input items where Rust produced 8. Resume assembly now identifies startup
   response items by canonical model-visible JSON (ignoring transient item IDs,
   harness metadata, and the runtime deferred-tools suffix), drops historical
   Responses Lite tool declarations/base instructions so the current prefix is
   rebuilt in Rust order, and retains changed historical context and user
   messages. `TestRunResumeAfterFailedTurnKeepsStartupPrefixOnceLikeRust`
   drives an actual first-turn `ResponsesAPIError(401)` followed by a successful
   resume and asserts one tools declaration, one current developer/skills/
   permissions/collaboration/environment context, and both user prompts. After
   rebuilding, the real `gpt-5.6-sol` / `hlp` run
   `gpt56sol-multi-turn12` captures the third semantic Go request with exactly
   8 items in Rust order: `additional_tools`, base developer, current skills,
   collaboration, multi-agent mode, environment, first user prompt, second
   user prompt. The Rust reference in `gpt56sol-multi-turn3` has the same type
   sequence and semantic roles; Rust's 18 physical requests are provider
   recovery retries collapsed into the same three semantic requests.
7. **Post-fix approval/error regression matrix remains closed** - after the
   failed-turn Responses Lite history change, `gpt56sol-regression-matrix1`
   reran the three lifecycle-sensitive scenarios against the installed Rust
   CLI and rebuilt Go binary using `gpt-5.6-sol` / `hlp`. `provider-failure`
   compares at zero differences with 12 Rust retry attempts versus two Go
   attempts for the same two semantic requests. `approval` compares at zero
   differences with three attempts/semantic requests on both implementations,
   including the accepted nested command lifecycle. `approval-deny` compares
   at zero differences with two attempts/semantic requests per implementation,
   including the Rust-style cancellation row and interruption boundary. The
   local recording proxy logs benign connection resets when each CLI closes
   keep-alive sockets; every scenario completed and wrote its comparison.
   `gpt56sol-regression-prompt1` additionally reruns the ordinary prompt/title
   baseline after the same fix: both implementations expose two semantic
   requests and the normalized comparison is also zero differences (12 Rust
   physical retries versus two Go attempts while `hlp` returns 401).
8. **Deterministic file-effect and sampling-interrupt lanes are closed** -
   `gpt56sol-deterministic-dynamic3` replaces the earlier 401-only probes with
   a local scripted Responses SSE server. `file-effect` makes the model issue a
   real `custom_tool_call` for `apply_patch`, verifies both workspaces contain
   the same `tui_effect.txt` bytes, and requires one completed `FileChange`,
   the raw call/output pair, the final agent message, two token observations
   and `task_complete`. Go no longer projects the raw apply-patch call as an
   empty duplicate `FileChange`; both the streamed agent item and execution
   call stay response-only while the validated output owns the single public
   lifecycle. `interrupt` streams delayed assistant deltas and presses Esc
   during active sampling. Both CLIs retain the same partial `ESSAY_START`
   screen, neutral interruption notice, completed user input, one token-count
   observation, developer `<turn_aborted>` marker, `turn_aborted`, and no
   `task_complete`. Its comparator deliberately ignores the number of text
   deltas written before Esc because client scheduling makes that count
   non-contractual. Both scenarios now report zero differences with
   `gpt-5.6-sol` / `hlp`. The scripted proxy records only frames actually sent
   on cancellation and suppresses benign keep-alive disconnect noise.
9. **Terminal-transcript local UI matrix is closed** -
   `gpt56sol-local-ui-matrix1` initially reported zero differences because the
   old comparator checked only broad screen markers. Direct snapshot review
   exposed three real Go drifts under `--no-alt-screen`: the fullscreen empty
   state blossom was painted into retained scrollback, the owned-screen
   composer discovery tip was also painted there, and `/fast` advertised the
   stale `Fastest inference with increased plan usage` description instead of
   the installed Rust CLI's `1.5x speed, increased usage`. Go now requires
   actual screen ownership for both the blossom and composer-gap tip, and its
   service-tier popup uses the current Rust-visible description. The shortcut
   overlay also restores Rust's conditional `← Agents (empty prompt)` entry
   between Voice and Subagents whenever command-center navigation is actually
   available. The harness now emulates CSI `Ps Z` backward-tab movement, which
   Go's renderer uses to position the final shortcut row, and compares each
   action-specific snapshot rather than only the final screen. Its local UI
   contract pins the absence of retained blossom/tip artifacts, the agents
   shortcut and Quit column, `/fast` text, model picker, and unknown-command
   notice. In the rebuilt `gpt56sol-local-ui-matrix5`, `startup`, `slash-help`,
   `slash-menu`, `slash-status`, `slash-model`, and `unknown-slash` all start
   successfully, make zero model requests, and report zero differences with
   `gpt-5.6-sol` / `hlp`.
10. **Unknown-command draft retention and status-card wrapping are closed** -
   direct review of the matrix snapshots found two differences that broad
   marker checks could not see. Rust validates an unknown slash command before
   consuming the composer, so its error row is followed by the unchanged draft;
   Go used to clear that draft. Both idle and running-turn submission now reject
   `CommandUnknown` before resetting the composer, preserving text, cursor,
   attachments, mentions, pending pastes, and local recall state. The rebuilt
   `gpt56sol-unknown-draft6` run retains
   `/no-such-alignment-command` twice (error plus composer) on both sides, makes
   zero model requests, and reports zero differences. The `/status` snapshot
   also exposed that Go capped the card at 100 columns and only split on ASCII
   spaces, while Rust uses the full history width and textwrap's Unicode line
   breaking with `NoHyphenation`. Go now uses its existing `uniseg` dependency
   for Unicode line-break opportunities, rejoins hyphen boundaries, and no
   longer caps the requested width. At a long Windows path, both implementations
   keep `D:` on the `Directory` field row and begin the remainder at the common
   continuation column. The harness contract now distinguishes this
   `drive-boundary` shape from the former `hard-split` shape: recomparing
   `gpt56sol-local-ui-matrix5` catches the old drift, while the rebuilt real
   `gpt56sol-status-wrap-long-path-verification-0001` run makes zero model
   requests and reports zero differences with `gpt-5.6-sol` / `hlp`.
11. **Terminal-owned frames now use Rust's natural content height** - direct
   row-by-row review of `gpt56sol-local-ui-matrix5` found another false zero
   difference: Go sized its transcript to the full 40-row terminal, placing the
   startup composer around row 32 and popup/picker surfaces around rows 17-24,
   while Rust passes `ChatWidget::desired_height(width)` to its inline terminal
   viewport and paints those surfaces immediately after the live transcript.
   Go now caps the terminal-owned transcript at its actual rendered row count
   while preserving the physical-screen cap and the final-row safety margin;
   alternate-screen ownership still fills the complete terminal. The shared
   one-row inset above Rust's entire bottom pane is now retained for slash
   popups and the shortcut guide as well as the ordinary composer, and panel
   pickers include their own top surface gap. Regression tests pin terminal
   height independence, the popup inset, final-row safety, and unchanged owned
   filling. The harness local-UI contract now compares each active surface's
   one-based anchor row, so content that merely exists at the wrong vertical
   position cannot pass. In the rebuilt real
   `gpt56sol-inline-natural-height2` run, `startup`, `slash-menu`, `slash-help`,
   and `slash-model` align at rows 8, 7, 7, and 8 respectively for both Rust
   and Go, make zero model requests, and report zero differences with
   `gpt-5.6-sol` / `hlp`.
12. **Inline status and hint rows now share Rust's footer budget** - the strict
   natural-height snapshots exposed one remaining vertical drift: on startup
   and in shortcut help, Rust reserves one of its two inline footer rows for
   the passive hint and truncates the long native status line to one row, while
   Go independently granted the status line two rows and then appended the
   hint as a third. Go now mirrors `FooterLayout`: one visible hint row is
   reserved before native or extension status height is measured; an owned
   screen applies the same rule to its two-to-four-row cap. When a slash popup
   hides the passive hint, the inline status surface may still use both rows.
   Unit coverage pins both allocations and extension-status ellipsis. The
   harness contract now records `status_surface_rows`: recomparing
   `gpt56sol-inline-natural-height2` detects the former startup/help drift,
   while rebuilt `gpt56sol-inline-footer-budget1` aligns startup, slash menu,
   shortcut help, and model picker with zero requests and zero differences for
   `gpt-5.6-sol` / `hlp`.
13. **Narrow selection descriptions now wrap with Rust's visual-row budget** -
   a real 80x24 rerun exposed two drifts hidden by the former marker-only
   comparison. Go's slash popup truncated `/ide` after `other cont…`, while
   Rust wrapped `context from your IDE` beneath the shared description column;
   the model picker likewise kept every description on one clipped row instead
   of wrapping Astra, Terra, and the previous-generation entries. The slash
   popup now reuses `RenderGenericRows` and `MeasureGenericRowsHeight` with
   `ColumnWidthAutoAllRows`, so rendering and transcript allocation share the
   same item window, description column, disabled-row semantics, and visual
   height. The model picker is now explicitly a `ListSelectionView`, enabling
   its existing wrapped-description path, and list-layout overflow preserves
   both Rust rows between the header and results: the header gap and blank or
   painted upper scroll indicator. Narrow unit regressions require complete
   descriptions, aligned continuation columns, and measured popup height. The
   harness now compares slash-menu visual/continuation rows and model-picker
   visual/continuation rows; recomparing `gpt56sol-local-ui-80x24-1` catches
   the old menu drift as 9/1 Rust rows versus 8/0 Go rows. After rebuilding,
   `gpt56sol-local-ui-80x24-3` aligns both affected real `gpt-5.6-sol` / `hlp`
   scenarios with zero requests and zero differences; the model picker is 17
   visual rows with four description continuation rows on both sides.
14. **Short narrow model pickers now fit wrapped rows before painting** - the
   first 60x20 matrix found that description wrapping could make Go's eight-item
   model window taller than the terminal. The terminal clipped its title and
   upper scroll indicator, while Rust measured wrapped result height and showed
   items 4 through 9 around the selected item 8. Go had treated
   `MAX_POPUP_ROWS` as both an item count and a terminal-row count. List-layout
   modals now retain the eight-item cap but shrink their visible item window
   against the measured visual-row budget, including both scroll-indicator
   rows, and preserve one successor after the selection when wrapping forces a
   smaller window. A 60-column, 20-row regression requires the complete title,
   upper indicator, rows 4-9, selected current model, footer, and a total height
   no greater than the terminal. The slash-menu comparator also stopped using
   its absolute screen anchor because randomized startup tips can change
   retained scrollback while its direct visual-row contract remains identical.
   After rebuilding, `gpt56sol-local-ui-60x20-2` gives byte-for-byte matching
   model-picker snapshots: 18 visual rows, seven description continuation rows,
   zero model requests, and `differences=[]` for both model picker and slash
   menu with `gpt-5.6-sol` / `hlp`.
15. **Panel pickers now inherit Rust's very-narrow description policy** - the
   48x16 matrix showed that Rust's model picker hid descriptions and retained
   all first eight numbered choices, while Go wrapped descriptions and could
   show only three items. Rust's `SelectionViewParams::picker()` is the source
   of truth: every panel picker uses `AutoAllRows` and
   `HideWhenNarrow { min_description_width: 24 }`. Go's `openModal` now applies
   the same defaults to `ModalKindPicker`. Its responsive renderer separates
   the eight-item cap from the terminal visual-row budget, searches one item at
   a time for the largest fitting window, uses the full painted row width,
   retains blank indicator rows when all choices fit, limits the auto-number
   gutter to the digit shortcuts 1-9, and restores the two-column footer inset.
   Regressions cover 80-column wrapping, 60x20 wrapped-row fitting, and 48x16
   description hiding. In `gpt56sol-local-ui-48x16-3`, the real Rust and rebuilt
   Go model pickers both occupy 13 visual rows, show choices 1-8 with no
   description continuations, make zero model requests, and report
   `differences=[]` with `gpt-5.6-sol` / `hlp`. The same matrix leaves a
   separate command-popup height issue for the next pass: Rust clips painting
   from the first selected command to the popup area, while Go currently lets
   the terminal scroll an over-tall rendered menu and exposes its tail.
16. **Very-short command popups now clip to Rust's paint area** - at 48x16 the
   slash menu's wrapped descriptions require more rows than the terminal can
   paint. Rust keeps the selected first command anchored and clips the bottom
   of the popup; Go previously emitted the whole rendered string, causing the
   terminal to scroll away the selected rows and expose the menu tail. The Go
   popup now distinguishes unbounded measurement from its actual visual-row
   budget, clips rendered rows from the selected top, and lets an over-tall
   popup borrow the optional second status row. The remaining one-row footer
   also follows Rust's native status rule: it fits the original logical line
   directly instead of wrapping first and discarding later segments. Focused
   regressions pin both paint-area clipping and one-row path visibility. After
   rebuilding, the real `gpt56sol-local-ui-48x16-6` slash-menu snapshots have
   11 menu visual rows, seven description continuation rows, one status row,
   zero model requests, and `differences=[]` for installed Rust and Go with
   `gpt-5.6-sol` / `hlp`.
17. **Narrow startup URL wrapping and its comparison contract are closed** -
   the complete 48x16 local-UI matrix exposed a startup-only vertical drift.
   When the selected rotating tip contained the bare ChatGPT desktop-app URL,
   Rust kept the URL atomic, applied the transcript's two-column indent, and
   let the physical terminal wrap the last `e` onto column zero. Go clipped
   each transcript row before painting, so the same over-wide URL stayed on
   one row and moved the composer up. Startup tooltip layout now materializes
   that terminal-edge wrap while preserving ANSI styling and the OSC-8 target;
   a focused regression pins the four-row 48-column result. A second real run
   showed why startup's absolute composer row itself cannot be compared across
   independent processes: each implementation randomly selects its tip, and
   valid tips have different wrapped heights. The harness therefore keeps the
   strict surface anchors for help, status, and unknown-command screens but
   excludes only startup's random-height anchor, while retaining its blossom,
   composer-tip, and status-row contracts. The rebuilt
   `gpt56sol-local-ui-48x16-startup9` run makes zero model requests and reports
   `differences=[]` for installed Rust and Go with `gpt-5.6-sol` / `hlp`; the
   preceding matrix7 had already aligned the other five local-UI scenarios.
18. **The 48x16 owned-screen local-UI matrix is closed** - the first
   alternate-screen pass exposed contracts that terminal-transcript mode does
   not exercise. Go painted a generic rotating discovery tip in the composer
   gap, although current Rust `app/composer_hints.rs` only supplies a real
   quota usage notice there; the gap now remains empty without such a notice.
   Native multi-row status wrapping now admits Rust's Unicode break after a
   Windows drive colon, keeping `D:` on the model row. Footer allocation pins
   the two-row startup status budget at the minimum owned height, one row while
   shortcut help owns the frame, and three rows while an over-tall command
   popup clips its own paint rectangle. The owned shortcut guide also keeps
   Rust's five-row transcript window, and the command popup reuses the two
   bottom-pane geometry rows that terminal-transcript mode reserves outside
   the popup. Harness submission now waits for the slash popup to synchronize
   before Enter and waits for command-specific `/status` and `/model` surfaces,
   eliminating completion-versus-submit races. Focused tests pin the drive
   boundary, all three status budgets, the tiny guide chrome, and the ten-row
   popup. After rebuilding, all six real scenarios in
   `gpt56sol-alt-ui-48x16-matrix8` (`startup`, help, menu, status, model, and
   unknown command) make zero model requests and report `differences=[]` for
   installed Rust and Go with `gpt-5.6-sol` / `hlp`.
19. **The 60x20 owned-screen local-UI matrix is closed** - increasing the
   alternate-screen viewport exposed four height and width assumptions that
   the 48x16 and inline matrices could not distinguish. Rust still caps the
   passive-hint startup status surface at two rows on a 20-row owned screen;
   Go previously expanded it to three. The owned shortcut guide preserves one
   additional transcript row at this height, clipping before `ctrl+j New line`.
   `/status` now gives the borderless card the full terminal width instead of
   subtracting the card's own two-column indent twice, so the Windows directory
   retains the `D:` boundary and a 36-column session ID remains on one line.
   Finally, an owned panel picker reuses the bottom pane's shared top inset
   rather than painting a second blank row; its extra visual row is spent above
   the current item, matching Rust's items 3-8 window and retaining the footer.
   Focused regressions pin the 20-row status allocation, help clipping, full
   status width, owned model window, and the absence of a duplicate picker
   inset while preserving the existing 48x16 and inline contracts. After the
   final rebuild, all six real scenarios in
   `gpt56sol-alt-ui-60x20-matrix4` (`startup`, help, menu, status, model, and
   unknown command) are ready, make zero model requests, and report
   `differences=[]` for installed Rust and Go with `gpt-5.6-sol` / `hlp`.
20. **The 80x24 owned-screen local-UI matrix is closed** - the first pass
   aligned five of the six scenarios and isolated one remaining shortcut-guide
   height step. Rust preserves one more transcript row when the owned viewport
   grows from 20 to 24 rows, clipping the two-column guide before
   `ctrl+r Search history`; Go previously spent that row on the guide and moved
   its surface anchor from Rust's row 9 to row 8. The owned shortcut sibling
   budget now preserves an additional transcript row at each tested 4-row
   viewport step (16, 20, and 24), while retaining the same resize summary and
   `/keymap customize` footer. A focused 80x24 regression pins the eleven-row
   clipped guide and keeps the 48x16 and 60x20 contracts in the same test run.
   After rebuilding, all six real scenarios in
   `gpt56sol-alt-ui-80x24-matrix3` (`startup`, help, menu, status, model, and
   unknown command) are ready, make zero model requests, and report
   `differences=[]` for installed Rust and Go with `gpt-5.6-sol` / `hlp`.
21. **The 120x30 owned-screen local-UI matrix is closed** - the wide viewport
   aligned five scenarios immediately and exposed the shortcut guide's next
   footer-allocation phase. At 120 columns the complete three-column guide fits
   without a resize summary, and at 30 rows Rust retains two native status rows
   beneath it. Go's short-screen shortcut special case still forced one status
   row, moving the otherwise identical guide down one row and truncating the
   working-directory tail. Shortcut status allocation now grows from one row
   on short owned screens to two at 30 rows, while remaining bounded by the
   ordinary footer budget. A focused 120x30 regression pins the two-row result
   alongside the earlier 48x16, 60x20, and 80x24 contracts. After rebuilding,
   all six real scenarios in `gpt56sol-alt-ui-120x30-matrix3` (`startup`, help,
   menu, status, model, and unknown command) are ready, make zero model
   requests, and report `differences=[]` for installed Rust and Go with
   `gpt-5.6-sol` / `hlp`.
22. **The 160x40 owned-screen local-UI matrix is stable** - this larger
   viewport is the first validation of the new wide-help allocation beyond its
   30-row transition. All six scenarios aligned on the first pass: the complete
   three-column shortcut guide stays at the same content height, and both Rust
   and Go retain exactly two native status rows rather than growing the footer
   again with terminal height. A focused 160x40 regression pins that two-row
   cap alongside the 120x30 transition test. The real
   `gpt56sol-alt-ui-160x40-matrix1` matrix (`startup`, help, menu, status,
   model, and unknown command) is ready on both implementations, makes zero
   model requests, and reports `differences=[]` for installed Rust and Go with
   `gpt-5.6-sol` / `hlp`.
23. **Owned-screen interruption no longer duplicates its outcome** - the
   existing interrupt scenario compared protocol requests and rollout events
   but ignored its before/after terminal snapshots, producing a false zero
   difference. At 80x24 both clients restored the composer and rendered Rust's
   neutral `■ Conversation interrupted - use /feedback if something went
   wrong` transcript row, but Go also painted `Interrupted current turn.` as a
   transient footer notice. The harness now compares a stable interruption UI
   contract: transcript notice present, composer restored, and no duplicate
   transient notice. It deliberately ignores the number of streamed essay
   paragraphs visible when Esc wins the 150ms chunk race. Replaying the old
   `gpt56sol-alt-ui-interrupt-80x24-1` evidence now reports an
   `interrupt-screen` difference. Go's interrupted-turn handler retains the
   diagnostic text for unfinished tool and activity failures but no longer
   assigns it to the footer notice; a focused model regression pins that only
   the transcript outcome is visible. After rebuilding, the real
   `gpt56sol-alt-ui-interrupt-80x24-2` run has two matching requests per
   implementation, aligned rollout/workspace contracts, and
   `differences=[]` for installed Rust and Go with `gpt-5.6-sol` / `hlp`.
24. **Owned-screen command-approval cancellation matches Rust end to end** -
   the first real 80x24 denial run exposed two comparator false positives and
   two unmeasured UI drifts. Rust's completion snapshot already contained the
   interruption marker even though its post-exit screen did not, and Go can
   persist an interim plus final token-count record where Rust coalesces one;
   the harness now compares the captured approval/completion screens and token
   usage presence rather than exit-screen markers or persistence batching. Its
   stable approval contract pins the Rust title, local environment, single
   reason, command and three choices, cancellation row, failed command with no
   output, neutral interruption, restored composer, and absence of internal
   diagnostics. Go's local approval broker now emits Rust's title and compact
   environment/reason body instead of generic justification, working-directory,
   sandbox, and prefix diagnostics. A denied dynamic exec result is normalized
   at both command-item and outer tool-output projections: the user command is
   retained with exit status 1 and `(no output)`, while the PowerShell encoding
   prelude, `Approval denied before running command.`, and disclosure row are
   removed. Regressions cover approval resolution before and after command
   completion, invisible and aliased outer states, and the actual dynamic-tool
   metadata path. Replaying `gpt56sol-alt-ui-approval-deny-80x24-1` with the
   strengthened comparator reduces the old result to the real UI contract
   difference. After rebuilding, the fifth real run at
   `gpt56sol-alt-ui-approval-deny-80x24-5` has two matching requests per
   implementation, aligned rollout/workspace/approval contracts, and
   `differences=[]` for installed Rust and Go with `gpt-5.6-sol` / `hlp`.
25. **Owned-screen command approval now records the accepted decision** - the
   existing allow scenario reported `differences=[]` because it compared
   requests, rollout events, and workspace effects but never read its approval
   or completion snapshots. Both implementations ran the command, displayed
   `APPROVAL_TOOL_OK`, received the `APPROVAL_DONE` follow-up, completed the
   turn, and restored the composer; only Go omitted Rust's
   `✔ You approved codex to run Write-Output APPROVAL_TOOL_OK this time`
   history row. The harness now compares a stable accepted-approval contract:
   the shared prompt surface, decision row, command/output, assistant response,
   completion footer, restored composer, and absence of interruption or a
   duplicate transient approval notice. Replaying
   `gpt56sol-alt-ui-approval-80x24-1` with this contract exposes the prior
   `approved_once` drift. The local approval broker now publishes an
   `ApprovalDecisionMsg` for successful choices as well as cancellation,
   mapping one-shot, session, and persisted-prefix choices to Rust's
   `ReviewApproved`, `ReviewApprovedForSession`, and
   `ReviewApprovedExecpolicyAmendment`. The model applies non-abort decisions as
   history only; cancellation suppression and denial normalization remain
   restricted to `ReviewAbort`, so the real command lifecycle is preserved.
   Focused broker and model regressions pin the decision message and the
   approval-row-plus-command-output sequence. After rebuilding, the real
   `gpt56sol-alt-ui-approval-80x24-2` approval run has three matching attempts
   and two completed requests per implementation with `differences=[]`; the
   shared-path guard run `gpt56sol-alt-ui-approval-deny-80x24-6` also remains
   at `differences=[]` for installed Rust and Go with `gpt-5.6-sol` / `hlp`.
26. **Owned-screen provider failure keeps one terminal error surface** - the
   current 80x24 baseline confirmed that both implementations preserve the
   prompt, restore the composer, emit the same terminal 401 text, and persist
   `task_complete.error` with
   `http_connection_failed { http_status_code: 401 }`. The existing comparator
   nevertheless returned a false zero difference because it did not inspect
   the failure snapshot: Go repeated the same 401 as an unprefixed transient
   notice below the composer after already rendering Rust's `■` transcript
   error. The harness now compares a stable provider-failure UI contract:
   terminal history error, retained prompt, restored composer, no stale working
   indicator, and no duplicate transient error. Replaying
   `gpt56sol-alt-ui-provider-failure-80x24-1` with the strengthened comparator
   reports the missing `provider-failure-screen` difference. Both the embedded
   completion error and app-server `turn.failed` paths now clear the footer
   notice after adding the deduplicated terminal history cell; focused model
   coverage pins one history error and a restored composer. After rebuilding,
   `gpt56sol-alt-ui-provider-failure-80x24-2` has two matching semantic requests,
   aligned rollout/workspace/UI contracts, and `differences=[]` for installed
   Rust and Go with `gpt-5.6-sol` / `hlp`. Rust's twelve physical HTTP attempts
   versus Go's two remain an authentication-recovery strategy difference folded
   into the same two semantic requests, not a terminal-behavior mismatch.
27. **Owned-screen basic success now has a self-contained validity gate and
   Rust-ordered assistant persistence** - the first current `prompt-basic`
   rerun reported `differences=[]` only because both clients received 401s from
   the stale default upstream, timed out after about 126 seconds, and recorded
   `basic_completed=false`. The harness now serves deterministic title and
   `TUI_ALIGN_7F3A` SSE completions for this scenario and rejects any comparison
   whose implementation did not observe both completed responses. Replaying
   `gpt56sol-alt-ui-prompt-basic-80x24-1` now reports `scenario-validity` for
   both sides instead of a false pass. The first valid run then exposed one
   rollout-only delta behind byte-equivalent terminal snapshots: Rust writes an
   assistant `AgentMessage item_completed` before its model-visible
   `response_item`, while Go wrote the same ID in the reverse order. Paginated
   rollout writing now delays only ordinary assistant response items until
   after their display completion; user, reasoning, tool, and response-only
   item ordering is unchanged. A focused writer regression pins the assistant
   ordering and existing replay tests preserve model-visible reconstruction.
   After rebuilding, `gpt56sol-alt-ui-prompt-basic-80x24-3` completes in 7.4s
   for Rust and 5.8s for Go, has two completed requests per implementation,
   aligned UI/workspace/rollout contracts, and `differences=[]` with
   `gpt-5.6-sol` / `hlp`.
28. **Owned-screen multi-turn success is self-contained and visually gated** -
   older multi-turn evidence could count prompt markers in failed 401 screens
   as completed turns because the scenario still proxied to the stale default
   upstream. The proxy now deterministically returns a title plus
   `TURN_ONE_42` and `TURN_TWO_84`, selecting the second reply from the complete
   request history. Each turn waits for both its screen marker and the expected
   number of completed responses; comparison rejects either missing completion.
   A dedicated UI contract also pins the retained first prompt/reply, second
   prompt/reply, one then two completion footers, restored composer, and absence
   of terminal errors or a stale working indicator. Python regressions cover
   response selection, two-turn validity, and the final screen contract. In the
   real second run, the second semantic request includes the expected
   `user, assistant, user` history suffix, proving the first response is in the
   next-turn context rather than merely painted on screen. The final
   `gpt56sol-alt-ui-multi-turn-80x24-2` run completes three requests on each
   implementation in 10.3s for Rust and 7.9s for Go, with aligned request,
   rollout, workspace, and UI contracts and `differences=[]` using
   `gpt-5.6-sol` / `hlp`.
29. **Owned-screen file effects now match Rust's exact diff gutter and
   disclosure surface** - the first valid 80x24 run produced the identical
   15-byte `TUI_EFFECT_9C2\n` file, two matching semantic requests, `DONE`, a
   completion footer, and a restored composer, yet the comparator returned a
   false zero because it did not inspect the reply snapshot. Rust rendered
   `1 +TUI_EFFECT_9C2` followed by `+ Show details`; Go inserted an extra space
   after the diff sign and exposed no disclosure control. The harness now
   requires the exact workspace content, observed `DONE`, completed responses,
   and a stable file-effect UI contract covering the prompt, summary, gutter,
   disclosure, reply, completion, idle composer, and absence of errors or stale
   working state. Replaying `gpt56sol-alt-ui-file-effect-80x24-1` now reports a
   `file-effect-screen` difference. Go's diff prefix now follows Rust's
   line-number-plus-separator-plus-sign layout, with content immediately after
   the sign, and live file-change cells attach the protocol item ID so the
   generic transcript disclosure row is painted just like resumed patch cells.
   Focused regressions pin add/delete/context gutter strings and disclosure for
   both started/completed and completed-only file-change lifecycles. After the
   required rebuild, `gpt56sol-alt-ui-file-effect-80x24-2` completes three
   physical attempts and two semantic requests per implementation in 7.9s for
   Rust and 5.5s for Go; both snapshots visibly contain the exact gutter and
   disclosure line, both workspaces contain the exact file bytes, and the
   request, rollout, workspace, and UI contracts report `differences=[]` using
   `gpt-5.6-sol` / `hlp`.
30. **Owned-screen basic success is now protected by an affirmative UI
   contract** - the deterministic prompt scenario already rejected incomplete
   request flows, but its comparator still proved only protocol, rollout,
   workspace, and marker equality. It could therefore miss a duplicated reply,
   missing completion footer, unrestored composer, terminal error, or stale
   working indicator when both implementations shared the same bad state. The
   new reply-screen contract requires the exact prompt, exactly one
   `• TUI_ALIGN_7F3A` response, exactly one completion footer, the idle composer,
   and no error or working surface. It validates each implementation against
   that expected shape in addition to comparing Rust with Go. Scenario validity
   also now requires the reply marker and exactly two completed responses, so a
   shared timeout or extra request cannot pass. Python regressions cover the
   strengthened state gate, a valid idle screen, and duplicated/stale output;
   the prior successful `gpt56sol-alt-ui-prompt-basic-80x24-3` evidence still
   replays with `differences=[]`. A fresh installed Rust/Go run at
   `gpt56sol-alt-ui-prompt-basic-80x24-4` completes exactly two requests in 7.4s
   and 5.7s respectively; both reply snapshots satisfy the affirmative contract
   and the request, rollout, workspace, marker, and UI comparisons report
   `differences=[]` using `gpt-5.6-sol` / `hlp`. No Go product code changed in
   this step, so the already rebuilt binary from section 29 remains the tested
   artifact.
31. **Code Mode command and usage persistence now follows Rust response
   boundaries** - a valid `command-basic` run exposed a rollout-only drift even
   though the terminal UI and workspace already matched. Go appended the nested
   `CommandExecution` after the final assistant message, while Rust records it
   between the outer custom tool call and output. The embedded exec collector
   already retained the command's `outerCallId`; its merge now uses that
   identity to insert the command immediately before the corresponding tool
   output instead of appending every nested command at the turn boundary. The
   next real comparison exposed the adjacent usage boundary: Rust writes each
   response's durable usage after its sampled item and its `token_count` after
   that response's tool results, whereas Go delayed both responses' usage until
   after the final assistant. Exec rollout persistence now groups items by
   response ID, carries nested commands through their outer call, and writes
   cumulative usage at each response boundary. Focused regressions pin both the
   command order and two-response usage interleaving. After rebuilding, the
   fresh installed Rust/Go run
   `gpt56sol-alt-ui-command-basic-80x24-order2` completes three physical attempts
   and two semantic requests per implementation; UI, request, workspace, and
   the full rollout event order report `differences=[]` using
   `gpt-5.6-sol` / `hlp`.
32. **Yielded Code Mode commands now complete on their polling call like
   Rust** - `command-basic` covered a command cell that briefly showed the
   background footer, but its one outer `exec` response completed the process
   without exercising the model-visible `session_id` and `write_stdin` path.
   The new deterministic `command-background` scenario runs a 12-second
   PowerShell command, returns after the unified executor's 10-second initial
   wait with a session ID, issues a second Code Mode call that invokes
   `write_stdin`, and only then returns `BACKGROUND_DONE`. Its affirmative
   validity and screen contracts require four completed physical responses,
   both tool results, one background-running footer, exactly one command/output
   and final answer, one completion footer, an idle composer, no approval/error
   or stale working state, and a byte-identical seeded workspace. The first
   three-second probe deliberately failed this gate on both clients because the
   Windows minimum initial wait let the command complete in the first call;
   extending it to 12 seconds made the lifecycle real. That valid comparison
   exposed one rollout drift: Rust withheld `CommandExecution item_completed`
   while the process was still running and emitted it once, immediately before
   the polling call's tool output, while Go completed the command at the first
   yielded result and emitted a generic `DynamicToolCall item_started` for the
   poll. The embedded exec collector now records yielded outer calls as
   response-only without a completed command and maps the finishing
   `write_stdin` output back to the original `event_call_id`, command, output,
   status, and exit code. A focused regression pins both outer calls as
   response-only and the single completed command at the polling boundary.
   After the required rebuild, the fresh installed Rust/Go run
   `gpt56sol-alt-ui-command-background-80x24-3` completes four physical and two
   semantic requests per implementation in 18.3s and 18.1s respectively;
   request, rollout, workspace, marker, and affirmative UI contracts all report
   `differences=[]` using `gpt-5.6-sol` / `hlp`.
33. **Nonzero Code Mode commands remain failed items inside successful turns**
   - the new deterministic `command-failure` scenario writes
   `COMMAND_FAILURE_OUTPUT`, exits with status 7, and then receives a second
   model response containing exactly `COMMAND_FAILURE_DONE`. Its affirmative
   screen contract requires Rust's neutral
   `Exited (status 7) Write-Output COMMAND_FAILURE_OUTPUT; exit 7` row, one
   output line, one final answer, one completion footer, a restored composer,
   no approval/error/stale-working surface, and an unchanged seeded workspace.
   The first real installed Rust/Go run passed those visible checks and the
   generic event-type comparison, but the new content-aware rollout contract
   exposed two hidden Go drifts: its successful `task_complete` omitted
   `root_turn_id` and persisted `last_agent_message: null`, and its nested
   `CommandExecution.command` split the script on whitespace instead of keeping
   Rust's resolved PowerShell argv ending in `-Command` plus the original
   script. The rollout recorder now accepts a successful final assistant message,
   and embedded exec completion writes the turn as its own causal root with
   that message. Nested Code Mode commands now retain the same resolved shell
   argv used by the live exec surface; yielded commands cache it by
   `event_call_id`, so a later `write_stdin` completion reuses the startup argv.
   Focused Go regressions pin the successful terminal payload and both immediate
   and yielded argv paths; Python coverage pins the failed command item
   (`status=failed`, `exit_code=7`, exact output and script), final agent message,
   causal root, and error-free task completion. After two required rebuilds,
   `gpt56sol-alt-ui-command-failure-80x24-3` completes three physical and two
   semantic requests per implementation in 6.5s and 5.8s, with request,
   content-aware rollout, workspace, marker, and affirmative UI contracts at
   `differences=[]`. The shared yielded-command guard run
   `gpt56sol-alt-ui-command-background-80x24-4` also remains at
   `differences=[]` using `gpt-5.6-sol` / `hlp`.
34. **Reasoning summaries now persist in Rust's display-before-history order**
   - the new deterministic `reasoning-basic` scenario explicitly enables
   `model_reasoning_summary=concise`, streams `REASONING_SUMMARY_51`, and then
   completes with exactly `REASONING_DONE_52`. Its affirmative gate captures a
   live reasoning frame before the final message and requires one summary, one
   reply, one completion footer, the restored composer, no error or stale
   working state, exactly two completed responses, and an unchanged workspace.
   The first probe intentionally failed this gate because the model's configured
   default was `none`; that shared omission proved why the scenario must control
   its reasoning-summary setting rather than treat two invisible summaries as
   parity. A short scripted delay then made the transient reasoning cell
   deterministic for both TUIs.
   - the first valid installed Rust/Go comparison
   `gpt56sol-alt-ui-reasoning-basic-80x24-3` aligned requests, workspace, and
   visible streaming/final UI but exposed a rollout-only drift. Rust writes the
   display-facing `item_completed Reasoning` before the same model-visible
   `response_item reasoning`; Go wrote the response item first. The paginated
   writer now defers reasoning response items until after their completed turn
   projection, matching its existing Rust-compatible AgentMessage treatment.
   A focused Go regression pins both reasoning and assistant ordering, while the
   content-aware Python contract also requires the exact summary in both rows,
   the final agent message, causal root, last message, and an error-free task
   completion. After the required rebuild,
   `gpt56sol-alt-ui-reasoning-basic-80x24-5` completes two physical and two
   semantic requests per implementation in 10.4s and 9.3s; request, rollout,
   workspace, marker, and affirmative UI contracts all report
   `differences=[]` using `gpt-5.6-sol` / `hlp`.
35. **Plan completion now opens Rust's implementation picker and preserves the
   tagged model history** - the old `plan-basic` scenario declared success after
   the proposed plan disappeared and the normal composer returned. That contract
   skipped Rust's actual post-plan state: an inline `Implement this plan?` picker
   with three choices, their descriptions, and `enter select · esc back`. The
   harness now waits for and snapshots that picker before sending Escape, requires
   every label and description, rejects leaked `<proposed_plan>` tags, and verifies
   the content-aware rollout sequence. Replaying the first valid run
   `gpt56sol-alt-ui-plan-basic-80x24-1` exposed both the missing Go picker and a
   rollout-history mismatch instead of reporting a false pass.
   - Tea now retains the completed plan markdown and whether the just-finished
   turn produced a Plan, then opens the picker only when collaboration modes and
   Plan mode are active and no queued input, popup/modal, rejected or pending
   steer, or rate-limit switch prompt owns the input surface. Rendering the
   selection as an inline bottom-pane picker fixes the centered overlay and
   composer corruption seen during the first implementation. Its labels,
   descriptions, and footer match Rust exactly. Selecting implement switches to
   Default and submits `Implement the plan.`; clear-context starts a fresh thread
   and submits the captured plan; stay remains in Plan mode; Escape closes the
   picker without leaving a stale cancellation notice. Focused Tea regressions
   pin the layout, gates, mode changes, submitted prompts, and fresh-thread path.
   - a pure tagged assistant response previously produced only the display-facing
   Plan projection. Exec rollout persistence now follows it with a response-only
   copy of the original assistant message, retaining `<proposed_plan>` for future
   model context while keeping the tags out of the TUI. The focused exec
   regression pins `item_completed Plan` before that tagged `response_item`.
   After rebuilding, the real installed Rust/Go run
   `gpt56sol-alt-ui-plan-basic-80x24-5` at 80x24 alternate-screen completes two
   physical and two semantic requests per implementation; request, workspace,
   affirmative picker UI, and content-aware rollout contracts all report
   `differences=[]` using `gpt-5.6-sol` / `hlp`.
36. **Implementing a proposed plan now keeps Rust's rendered history and
   terminal semantics** - `plan-basic` proved that the picker opened, but did
   not press its default action. The new deterministic `plan-implement`
   scenario selects `Yes, implement this plan`, waits for the generated
   `Implement the plan.` turn and `PLAN_IMPLEMENTED_63` response, and requires
   three completed requests, a closed picker, two completion footers, an idle
   composer, an unchanged workspace, and no leaked tags, error, or stale
   working state. Its first real 80x24 run superficially reported zero
   differences, but direct snapshot review showed that Go displayed the raw
   `- PLAN_STEP_62` Markdown while Rust rendered `• PLAN_STEP_62`. The screen
   contract now pins the rendered bullet in both picker and completed history;
   replaying that run correctly reports Go invalid.
   - Tea already chose the Markdown-aware proposed-plan constructor, but that
   constructor treated an empty configured theme ID as if no renderer were
   available. The cell now records the caller's explicit Markdown-rendering
   intent separately from the optional theme name: the themed constructor uses
   the default Markdown style when the name is empty, while the plain
   constructor retains its raw fallback. A focused history-cell regression
   locks both behaviors. The rebuilt `plan-basic` and `plan-implement` guard
   run `gpt56sol-alt-ui-plan-markdown-80x24-2` aligns the rendered bullet and
   passes both affirmative screen contracts.
   - strengthening the implementation rollout contract then exposed a second
   hidden difference. Rust completes the Plan-only turn with
   `last_agent_message: null`, while Go stored the entire tagged plan even
   though it was already retained as a response-only model-history message.
   Exec completion now removes the proposed-plan block before deriving the
   terminal message: a pure plan has no last agent message, while prose outside
   the tags remains visible. Focused Go and Python regressions pin the two turn
   completions, the Plan/display-history order, the generated implementation
   user message, and the final AgentMessage/display-history order. After the
   required rebuild, `gpt56sol-alt-ui-plan-implement-80x24-3` completes three
   physical and semantic requests per installed implementation in 12.2s and
   10.0s; request, workspace, affirmative UI, marker, and content-aware rollout
   contracts all report `differences=[]` using `gpt-5.6-sol` / `hlp`.
37. **Clear-context plan implementation now creates Rust's isolated handoff
   thread and attachment-backed prompt** - the new deterministic
   `plan-clear-context` scenario selects the second implementation option and
   follows the resulting turn through completion. The first real installed
   Rust/Go run, `gpt56sol-alt-ui-plan-clear-context-80x24-1`, exposed a real
   behavioral split: Rust issued four completed requests and finished in 14.9s,
   while Go issued only three and took 70.3s. Although Go painted the fresh
   answer, its completed screen still contained the old proposed plan and its
   implementation request carried that plan inline. Rust instead created a
   distinct clear-source thread, wrote the accepted Markdown to
   `$CODEX_HOME/attachments/<uuid>/approved-plan.md`, and submitted only
   `Read the approved plan at <path> and implement it.` with
   `history_initialization=cleared`.
   - Go's picker previously reset the in-memory Tea state itself and submitted
   the captured plan as the new prompt. It had no host authority to reserve a
   real session, persist the clear start source, or create the attachment. The
   clear-context action now asks the interactive host to prepare the handoff;
   Tea waits for that result, atomically adopts the returned thread, clears the
   old transcript, and submits the prepared request. The host starts a
   paginated thread with `sessionStartSource=clear`, writes the approved-plan
   attachment, and shares the app-server approved-plan payload contract. If the
   file cannot be written, it preserves the same short prompt and supplies the
   plan only as hidden `agent.proposed_plan` fallback context. Request cloning
   also retains the explicit history-initialization marker.
   - Focused Tea coverage pins the asynchronous prepared-thread adoption, and
   an app-layer regression creates the real clear-source record, reads the
   generated file byte-for-byte, and verifies the file-reference prompt,
   absence of fallback items, and `cleared` history. The harness now requires
   the second picker option, exactly four completed responses, two distinct
   semantic turn threads with `new` then `cleared` initialization, and two
   distinct rollout sessions. Its fresh rollout must contain only the approved
   plan file prompt plus `PLAN_FRESH_64`; the original request, tagged plan, and
   fallback plan output are forbidden, as are their remnants in the completed
   screen. Python regressions cover these request, rollout, validity, and UI
   contracts.
   - After rebuilding, the fresh installed Rust/Go run
   `gpt56sol-alt-ui-plan-clear-context-80x24-2` completes four physical and
   semantic requests per implementation in 14.9s and 12.4s respectively. Both
   create two rollout sessions, leave the seeded workspace unchanged, show only
   the fresh implementation reply with a restored composer, and report
   `differences=[]` across request, rollout, workspace, marker, and affirmative
   UI contracts using `gpt-5.6-sol` / `hlp`.
38. **Staying in Plan mode now preserves Rust's picker viewport and reopens the
   implementation choice after the next plan** - the third `Keep planning`
   branch previously had focused Tea coverage but no real Rust/Go terminal
   comparison. The deterministic `plan-stay` scenario selects that branch with
   two Down presses, verifies that the picker closes and the composer returns,
   submits a second planning request, and requires the implementation picker to
   open again. Reopening it proves that the selection retained Plan mode instead
   of merely dismissing the first picker. Content-aware request, rollout,
   validity, and screen contracts pin the two tagged plans, both planning turns,
   the second picker, the restored composer between turns, and the absence of
   errors or stale working state.
   - the first valid installed comparison
   `gpt56sol-alt-ui-plan-stay-80x24-1` aligned all three requests and the durable
   rollout, but exposed one visible overflow difference when the second picker
   opened: Go retained the previous turn's `Worked for` footer on the first row,
   while Rust had already scrolled that stale metadata out. Rust's owned
   transcript follows the newest history row with an empty tail while this
   picker owns the bottom pane. Tea now adds the same render-only transcript
   tail row for the plan implementation picker, advancing an overflowing
   viewport without changing durable history. A focused regression pins that
   the prior footer disappears while the newest plan tail and picker remain
   visible.
   - after rebuilding, the fresh installed Rust/Go run
   `gpt56sol-alt-ui-plan-stay-80x24-2` completes three physical and semantic
   requests per implementation in 15.3s and 13.6s. The final 24-line picker
   snapshots are line-for-line equivalent, and request, rollout, workspace,
   marker, and affirmative UI contracts report `differences=[]` using
   `gpt-5.6-sol` / `hlp`.
   - the shared picker guard
   `gpt56sol-alt-ui-plan-picker-tail-guard-80x24-1` keeps `plan-basic` and
   `plan-implement` at zero differences. Its initial `plan-clear-context`
   comparison produced four request false positives because generic request
   normalization sorted title requests by content hash; implementation-specific
   approved-plan UUID paths reversed the old/fresh title pairing. The comparator
   now groups requests by semantic kind while preserving first-seen order inside
   each kind, which still normalizes the title/turn race without letting random
   paths change semantic order. A dedicated Python regression locks that rule;
   replaying the existing guard state now gives `differences=[]` for all three
   scenarios without issuing new model requests.
39. **Reduced-motion status clocks now target the next displayed-second
   boundary, with reference-version drift made explicit** - upstream Rust
   commit `fe6dca3422` fixes a static status row whose elapsed clock stopped
   repainting when `tui.animations=false`. The new deterministic
   `reduced-motion-timer` scenario disables animations, holds a scripted turn
   open for more than two seconds, captures the initial and advanced working
   rows, and requires the clock to progress from 0-1s to at least 2s before the
   single `TIMER_DONE_67` reply, completion footer, and idle composer. Its
   affirmative validity and screen contracts reject a shared timeout or a
   visually stalled clock.
   - the first installed comparison
   `gpt56sol-alt-ui-reduced-motion-timer-80x24-1` exposed a reference-version
   split rather than a Go regression. Go 1.1.1 painted `Working (0s)` and then
   `Working (2s)` with the reduced-motion static indicator. The installed Rust
   CLI is 0.172.0 and painted `Working (0s)` until the response completed,
   reproducing the exact defect already fixed in the newer checked-out Rust
   source. The comparator therefore correctly reports Rust invalid and Go
   valid; this result must not be normalized to a false zero difference or used
   to roll Go back to the stale binary behavior.
   - Go already had a one-second status-row command chain, so the user-visible
   upstream fix was present. Its static cadence still used a fixed one-second
   delay, while current Rust schedules at the next whole second of displayed
   elapsed time. Tea now subtracts the elapsed fractional second for a visible,
   running static row. A focused regression starts at 250ms and pins a 750ms
   next-frame delay; it failed at 1s before the fix and passes afterwards.
   Hidden or paused rows retain the existing low-frequency command check so the
   Go event-loop architecture can restart without a separate scheduler owner.
   - after rebuilding, the second real run
   `gpt56sol-alt-ui-reduced-motion-timer-80x24-2` again completes two requests
   per implementation. Go satisfies every source-current timer, reply,
   workspace, and completion contract; installed Rust 0.172.0 remains the sole
   invalid side, documenting that the installed comparison oracle lags source
   commit `fe6dca3422` instead of concealing the version boundary.
40. **MCP startup no longer overwrites terminal lifecycle status** - current
   Rust commit `c587ff1f0b` separates the terminal's OSC 7501 program status
   from bottom-pane MCP activity. MCP startup by itself must leave the terminal
   `idle`; a user turn changes it to `working`; an unread completed result stays
   `done` even while MCP servers continue starting or reload. Go's
   `desiredProgramStatus` still called `isTaskRunning`, whose broader UI meaning
   intentionally included `mcpStartupActive`, so it reported `working` before
   any user turn and could hide `done` behind a long MCP round.
   - a focused Go regression reproduces the Rust program-status sequence with
   an MCP start, a turn begun before readiness, completion, and a later active
   MCP round. It failed first because MCP-only state was `working`. The terminal
   lifecycle derivation now uses only user-turn/review activity, pending steers,
   active goals, blocking requests, and the stored turn result. MCP startup
   remains fully visible in its bottom-pane status row; only the terminal-level
   lifecycle signal is decoupled.
   - the deterministic `mcp-program-status` scenario configures a real local
   MCP process that deliberately withholds its handshake, then records the raw
   OSC 7501 state before user input, during a model turn, and after the single
   `MCP_STATUS_DONE_68` reply. Its first probe exposed two harness assumptions:
   installed Rust does not paint the same MCP startup row, and this path emits
   one model response rather than a separate title response. The strengthened
   contract therefore uses the protocol state itself as the cross-version MCP
   oracle and requires exactly one completed request, while reply, completion,
   composer, workspace, and error checks remain affirmative.
   - after rebuilding, `gpt56sol-alt-ui-mcp-program-status-80x24-2` completes
   one request per implementation in 9.3s and 7.3s. Go reports the current
   source contract `idle -> working -> done` and is valid throughout. Installed
   Rust 0.172.0 reports `working -> working -> working`, reproducing the defect
   fixed by the newer checked-out source. The comparison intentionally retains
   Rust invalid / Go valid instead of normalizing this reference-version drift
   into a false zero difference.
41. **Unicode fuzzy-file highlights now carry an explicit index unit and never
   split a grapheme** - upstream Rust commit `df06542138` makes the file-search
   boundary explicit: app-server responses use grapheme offsets, while terminal
   renderers use Unicode scalar offsets expanded to every scalar in a matched
   grapheme. Go previously mixed both contracts behind `ComputeIndices`.
   `Score` advanced and returned UTF-8 byte positions even though the popup
   consumed rune positions; mentions v2 then converted those supposed rune
   positions back to grapheme positions. The first regression captured the
   defect exactly: `target` in `e\u0301/👩‍💻target.txt` returned byte offsets
   `[15,16,17,18,19,20]` instead of scalar offsets `[6,7,8,9,10,11]`, and
   `e👩t` returned only `[0,4,15]` instead of the full matched graphemes
   `[0,1,3,4,5,6]`.
   - `filesearch.Options` now selects `IndexUnitNone`, `IndexUnitGrapheme`, or
   `IndexUnitScalar`. Matching counts scalars, expands a hit across its complete
   extended grapheme, and converts only at the requested output boundary.
   Basename promotion applies offsets in the same selected unit. Focused
   regressions pin both basename and full-path results: scalar `target` and
   `e👩t` yield `[6..11]` and `[0,1,3,4,5,6]`; grapheme output yields
   `[3..8]` and `[0,2,3]`. Both the one-shot app-server method and streaming
   notification explicitly request grapheme offsets, preserving the public
   protocol contract.
   - Go's TUI currently reaches file search through that app-server surface,
   unlike Rust's direct scalar-index manager. The Tea result boundary therefore
   expands protocol grapheme offsets back to all scalar offsets before handing
   them to mentions v2. `FileMatchToRow` now preserves those scalar offsets,
   and both mention parent paths and the legacy file popup render whole
   graphemes when any contained scalar matches. Regressions cover the protocol
   conversion, joined emoji and combining-mark ANSI boundaries, and a parent
   match after `👩‍💻` without accidentally emphasizing the emoji.
   - the new local `unicode-file-search` scenario seeds
   `👩‍💻afteremoji/report_beta.rs`, types `@afteremoji`, and captures both the
   resolved terminal cell styles and the raw ANSI stream. It requires the
   parent text after the joined emoji to be bold, forbids the emoji from being
   treated as the match, issues no model requests, and leaves the workspace
   unchanged. Early probes exposed only harness defects (task rows crowding the
   result and a hard-coded Windows separator), which were tightened rather than
   normalized away. The final installed Rust/Go 80x24 alternate-screen run
   `gpt56sol-alt-ui-unicode-file-search-80x24-4` completes in 5.1s and 3.6s;
   screen-cell, raw-ANSI, marker, workspace, request, and rollout contracts all
   report `differences=[]` using `gpt-5.6-sol` / `hlp`.
   - final gates pass: `filesearch` (0.034s), full `appserver` (267.376s), all
   `tui/...` packages including `tea` (43.173s), Python harness 57/57,
   `py_compile`, `go vet -p 1 ./...`, focused gofmt and diff checks, and the
   required final Codex Go 1.1.1 build with every packaged helper.
42. **Matching file-link labels now render once while retaining formatting and
   target metadata** - upstream Rust commit `588439645d` changes the local-link
   contract from unconditional `label (target)` output to a comparison between
   the label's visible text and the displayed target. An identical label is the
   target and appears once; a descriptive label or a label missing an anchor
   still keeps the target in parentheses. Go's source preprocessor instead
   appended every explicit local-path target and did not classify bare relative
   destinations such as `docs/guide.md` at all. The first focused regression
   captured the old renderer exactly: the bare case became
   `docs/guide.md /docs/guide.md`, ``[`guide`.md](guide.md)`` became
   `guide.md /guide.md`, and the narrow-table path appeared twice. A multiline
   label also collapsed `first\\` plus the authored newline into
   `first second /guide.md`.
   - link preprocessing now uses the sidebar file parser for bare relative
   destinations, while explicit `./`, absolute, file-URL, home, UNC, and drive
   paths keep their existing normalized display. It strips only inline markup
   for the equality decision, re-emits the original label when equal, and
   appends a code-styled target only when unequal. Bare anchors remain verbatim
   (`guide.md#L12`) so information is not normalized away; explicit local
   anchors retain the formatted display. Colon ranges now accept both the
   authored ASCII hyphen and the rendered en dash, allowing
   `source.rs:2-4` to classify as one file target.
   - the local-file annotator now finds a path through its ANSI-stripped visible
   row and maps that span back to raw bytes before adding OSC-8. This lets a
   single link cover labels split across inline-code or bold SGR spans without
   discarding their formatting, while preserving the established SGR-before-
   OSC ordering used by theme tests. A private layout marker carries hard
   breaks inside labels through Glamour and restores them after annotation.
   Regressions cover equal bare paths and source ranges, unequal labels and
   hash anchors, formatted labels with one complete link range, 20/50-column
   table fallback, and the authored multiline label.
   - the new deterministic `matching-file-link` harness response paints a plain
   matching label, a formatted matching label, and an anchored non-match in a
   real 80x24 alternate screen. It validates two completed requests, unchanged
   workspaces, a restored composer, exact visible line counts, and captures raw
   OSC-8 destinations. Run
   `gpt56sol-alt-ui-matching-file-link-80x24-2` establishes a deliberate
   reference-version boundary: Go 1.1.1 satisfies the current-source contract,
   showing each matching target once and retaining the anchored target;
   installed Rust 0.172.0 still repeats `docs/guide.md (docs/guide.md)` and
   `guide.md (guide.md)`. The frozen Rust checkout at `57b493a648` contains
   `588439645d`, so the comparator truthfully retains Rust invalid / Go valid
   rather than rolling Go back or reporting a false zero difference. The raw
   stream additionally records Go's absolute file OSC-8 destinations; the old
   installed Rust build emits none.
   - final gates pass: focused regressions and full `tui/markdown` (0.307s), all
   `tui/...` packages including `tea` (43.414s), Python harness 58/58,
   `py_compile`, `go vet -p 1 ./...`, focused gofmt and diff checks, and the
   required final Codex Go 1.1.1 build with every packaged helper.
43. **Inline local Markdown images now load asynchronously for visible settled
   replies and paint through the real terminal path** - upstream Rust commit `c7005a3d84`
   replaces an assistant reply's image alt text with a local preview only when
   the rich transcript is attached to a local workspace and the terminal has a
   supported image protocol. Copy, Find, remote workspaces, failed loads, and
   narrow layouts retain the original alt text. Go already has bounded
   Kitty/Sixel transcript decoding and placement for message-level generated or
   inspected images, but its Markdown renderer previously exposed no trusted
   image metadata to that placement layer.
   - a focused regression was added first and failed to compile because
   `LocalMarkdownImages` and `LocalMarkdownImage` did not exist. It covers
   relative, percent-escaped, absolute, remote, source-located, link-nested,
   table-contained, empty-alt, multiline-alt, and reference-style images, plus
   the requirement that relative targets have an absolute workspace root.
   - `tui/markdown/local_images.go` now supplies the narrow parsing boundary.
   It walks the same GFM AST as the transcript renderer, preserves image alt
   text as logical copy/search content, reuses `SidebarFileLinkForDestination`
   for URL decoding and target validation, rejects locations/tables/nested
   links, and returns only cleaned absolute local-disk paths. On Windows it
   additionally rejects root-relative and UNC-like results without a disk
   prefix, matching Rust's absolute-disk safety check.
   - the new regressions pass (`go test ./tui/markdown -run
   LocalMarkdownImages -count=1`, 0.127s), the complete Markdown package passes
   (0.311s), and the required Codex Go 1.1.1 build produced the CLI and every
   packaged helper. The next slice must attach this metadata to assistant
   layout rows, asynchronously reuse the existing generated-preview loader,
   substitute only successfully loaded labels, and then add the real 80x24
   installed-Rust/Go differential scenario; this entry deliberately does not
   claim those remaining behaviors are complete.
   - the next failure-first slice closes Rust's bounded negative-cache contract
   before layout starts requesting previews. Go previously deleted a cache key
   whenever `os.Stat` failed or decoding rejected a file, so a missing or
   malformed Markdown image would be retried on every frame. The focused test
   captured both failures as `entries=0 order=0`; a 33-path miss set likewise
   retained no bounded history.
   - the shared transcript image cache now retains successful decodes, missing
   files, and decode failures under the same 32-entry FIFO bound used by Rust's
   Markdown image loader. File existence, size, and modification time remain
   part of the lookup: creating a formerly missing image or replacing an
   invalid one triggers a fresh decode instead of making a negative result
   permanent. Existing generated/inspected-image behavior continues to use the
   same cache without a parallel decoder implementation.
   - focused image/cache tests pass (0.216s), followed by complete Markdown
   (0.321s) and Tea (43.146s) packages. The mandatory Codex Go 1.1.1 build also
   produced the CLI and every packaged helper. Inline row substitution and the
   real differential scenario remain explicitly outstanding.
   - an explicit state-transition regression now proves negative entries are
   advisory rather than permanent: a missing path becomes previewable after a
   PNG is created, and an invalid file becomes previewable after replacement.
   Both transitions reuse their existing FIFO slot instead of duplicating the
   key. The focused transition/cache suite passes in 0.128s together with Tea
   vet, formatting, and diff checks.
   - the core rich-transcript layout is now connected. For a successfully
   resolved assistant image with a non-empty label, Tea removes Glamour's full
   `Image: label → target` presentation, splits surrounding prose into before
   and after rows, reserves the generated-preview rows at that exact position,
   and places the graphic after the two-column assistant indent. Missing,
   remote, and over-wide previews retain their original text and produce no
   plan. The original message remains unchanged, so raw/copy/search inputs do
   not inherit the painted-row substitution.
   - a second cache fix records local Markdown image paths in the transcript
   layout's file-state fingerprint, not only `Message.ImagePath`. A focused
   regression first renders a missing-file fallback, creates the PNG without
   mutating the message, and verifies that the same cached transcript now
   rebuilds into one inline placement instead of returning stale rows.
   - failure-first evidence caught three absent contracts in sequence: no
   inline horizontal offset in `transcriptImagePlan`; a residual `Image:`
   prefix after replacing only the alt; and a residual `→ /chart.png` target
   after replacing the prefix. The final metadata therefore retains the source
   destination and replaces the complete rendered image presentation.
   - focused Markdown (0.230s) and inline Tea (0.259s, then 0.103s after the
   cache invalidation regression) pass. Complete Markdown (1.212s), Tea
   (66.514s), transcript_image (1.729s), and all `tui/...` packages including a
   final Tea run at 43.103s pass; `go vet -p 1 ./...` exits zero. Every product
   edit was followed by a successful Codex Go 1.1.1 build with all packaged
   helpers. Empty-alt/multiline placement, off-render-thread loading, and the
   real installed-Rust/Go scenario remain outstanding and are not claimed here.
   - the Rust fixture's multi-image shapes are now covered directly. One reply
   contains adjacent labeled/empty-label images and a later multiline label
   between surrounding prose; all three resolve to separate placements while
   their labels/targets disappear and `Before` / `after.` remain. The initial
   run produced only one plan, left `/second.png`, and kept `Image: two lines →
   /second.png`, exposing both the post-split scan cursor and source-vs-visible
   label normalization defects.
   - the layout now resumes scanning at the image region's trailing fragment,
   collapses multiline source labels with the renderer's whitespace semantics,
   and treats an empty label's visible destination as the replaceable image
   presentation. The focused inline suite passes in 0.130s. The mandatory build
   and Markdown (0.351s) / transcript_image (0.447s) gates pass. The first Tea
   full run hit an unrelated mouse disclosure timing failure; that exact test
   passed alone (0.791s) and an unchanged full Tea rerun passed (42.939s), so no
   unrelated disclosure code was altered.
   - the first real terminal probe exposed a fixture failure rather than a
   protocol-detection failure: the original one-pixel PNG reached the real
   `transcript_image.LoadGenerated` path and failed with `png: invalid format:
   zlib: invalid checksum`. The harness and Model-pipeline regression now use a
   valid one-pixel PNG. With the synchronous prototype, real run
   `gpt56sol-alt-ui-markdown-inline-image-80x24-3` then proved the complete Go
   placement path: the loaded label disappeared, surrounding `Before` /
   `after.` and the missing fallback remained, the composer returned, and four
   Kitty control sequences were emitted.
   - the PTY screen oracle also needed to distinguish terminal graphics from
   printable content. Pyte does not understand Kitty's `ESC_G ... ESC\\`
   protocol and previously painted its base64 payload into the screen. The
   harness now strips only complete Kitty graphics sequences from the bytes
   fed to Pyte, retains the raw ANSI stream for sequence assertions, and carries
   a partial sequence safely across reader chunks. The new cross-chunk tests
   pass with the full Python harness suite.
   - the product path now follows current Rust's asynchronous ownership model.
   A render records unresolved local-image requests, but one bounded decoder per
   Model starts only for a request whose reply row is inside the transcript
   viewport. The decoder result returns through the Bubble Tea event loop,
   caches both hits and misses, invalidates the affected layout, and schedules
   a repaint; no image I/O runs on the draw thread. Stale requests are pruned by
   message identity and text. The active streamed reply is excluded until its
   terminal turn event, while older visible settled replies may load normally.
   Focused regressions cover the real image loader, visible-vs-offscreen
   selection, one decoder in flight, and the running-to-completed boundary.
   - the first asynchronous real runs (`...-80x24-4` and `...-80x24-5`)
   correctly retained the fallback but emitted no Kitty sequence. Failure-first
   event coverage isolated the cause outside the image scheduler: final
   `item.completed` reconciled the message but Go left
   `activeAssistantDeltaItemID` set after `turn.completed`, so the streaming
   guard filtered that reply forever. Terminal app-server and embedded
   completion/failure/interruption paths now close both active stream identity
   fields. Final-item completion still keeps the stream active until the turn
   boundary, preserving partial-answer and late-cloud ordering semantics.
   The new real-sequence regression failed first with active id `reply-image`
   and passes after the lifecycle correction.
   - after the required rebuild, Go-only run
   `gpt56sol-alt-ui-markdown-inline-image-80x24-6` is valid: completion and
   workspace contracts pass, the loaded label/path are absent, `Before`,
   `after.`, and the missing fallback remain, the composer is restored, and the
   raw stream contains two Kitty graphics sequences. Fresh installed comparison
   `...-80x24-7` repeats the valid Go result with two requests and two Kitty
   sequences. Installed Rust 0.172.0 emits zero sequences and retains the label;
   the checked-out source explicitly contains commit `c7005a3d84` and its 810
   lines of inline-image implementation, so the retained Rust-invalid / Go-valid
   difference is reference-version drift rather than a Go regression.
   - final gates pass after the terminal-stream lifecycle fix: Markdown
   (0.366s), transcript_image (0.664s), focused async/phase/cloud coverage,
   Tea (43.185s), and all `tui/...` packages including Tea (43.106s).
   Python harness tests are 60/60, `py_compile`, `go vet -p 1 ./...`, focused
   gofmt, and diff checks all pass. The first Tea full run hit the same unrelated
   disclosure mouse timing failure recorded above; its exact test passed alone
   (0.793s) and an unchanged full rerun passed. A final product build is run
   after all source and documentation edits.
44. **`/diff` now opens and refreshes one bounded sidebar reader when the split
   is available** - upstream Rust commit `cd30214700` synchronously selects a
   synthetic Diff document, leaving the parent conversation visible, while its
   Git read finishes asynchronously. Go previously always replaced the TUI with
   the full-screen static pager even though its sidebar document system and the
   required Rust `slash_diff_sidebar.snap` asset were already present.
   - `update/plan_2026_11_29_cd30214700.md` freezes Go
   `6df2cd6c5c`, Rust checkout `57b493a648`, the target commit, dirty-worktree
   boundary, affected TUI domain, and the opening/reuse/refresh/stale/fallback/
   large-patch contracts. No pull, reset, clean, commit, or push was performed.
   - failure-first `sidebar_diff_like_rust_test.go` initially observed zero Diff
   tabs after dispatch. The completed implementation reuses the existing
   sidebar tab strip and reader: a wide owned workspace creates or reselects a
   single `Diff` tab synchronously; a refresh retains the old patch and scroll,
   paints `Refreshing…`, and records a new request identity. Completion updates
   only the tab holding that identity, never steals focus, ignores a closed tab,
   and removes a tab whose invoking thread or cwd is no longer current. Narrow
   or unavailable splits retain the original `/ D I F F` pager.
   - Diff is an explicitly read-only source rather than a disguised file: it
   exposes no local/web links, path actions, or file watch; a Diff-only sidebar
   does not arm the three-second watch timer. ANSI patch rows remain intact.
   Empty output becomes italic `No changes detected.` text and Git/
   read failures use the same public messages as the pager.
   - large patches are split into 128-line raw chunks. Normal layout, scrolling,
   resizing, refresh, Find, and pointer selection address rows through one
   decoded chunk cache rather than filling the generic document `renderLines`
   slice. A 66,001-line regression proves the final hunk survives end-scroll,
   resize, and refresh; Find locates row 66,000 without materializing the
   off-screen tail.
   - deterministic `sidebar-diff` E2E seeds a real committed Git repository and
   one working-tree addition. Final Go 1.1.1 run
   `gpt56sol-alt-ui-sidebar-diff-go-120x24-final` is valid at 120x24 with zero
   model requests and an unchanged workspace: `Diff ×`, the
   `+sidebar alignment` hunk, parent transcript, idle composer, and reader
   footer share the screen. The 80-column probe correctly exercised the pager
   fallback because the existing split threshold is 100 columns.
   - installed comparison `gpt56sol-alt-ui-sidebar-diff-120x24-2` records Go
   valid and installed Rust 0.172.0 invalid/old-surface. The current checked-out
   Rust source contains `cd30214700`, its Diff reader tests, and the required
   snapshot, so this is retained as reference-version drift rather than hidden
   by weakening the comparator.
   - final gates pass after the cwd-identity and watch-lifecycle review:
   focused sidebar/diff regressions, all `tui/...` packages (Tea 56.965s),
   Python harness 61/61, `py_compile`, `go vet -p 1 ./...`, focused gofmt, and
   `git diff --check`. The final required Codex Go 1.1.1 build produced the CLI
   and every packaged helper.
45. **Command Center worktree identities now resolve outside the UI path** -
   upstream Rust commit `afe555b9d3` replaced synchronous repository/symlink
   probes with saved-path fallback groups plus bounded detached resolution. Go
   previously called `RepositoryIdentityForCWD` and `filepath.EvalSymlinks`
   from `View.recomputeProjectGroups`, so opening, refreshing, or enabling a
   local Command Center could block indefinitely on a slow mount.
   - `update/plan_2026_11_29_afe555b9d3.md` freezes Go
   `6df2cd6c5c`, Rust checkout `57b493a648`, target commit, dirty-worktree
   boundary, affected shared/Tea/standalone surfaces, and the background worker,
   notification, selection, Cloud, and reopen contracts. No pull, reset, clean,
   commit, or push was performed.
   - failure-first `workspace_groups_background_like_rust_test.go` initially
   failed to compile because no retained resolver state, subscription, or
   background refresh API existed. `WorkspaceGroups` now de-duplicates cwd
   values, paints their saved paths immediately, runs at most four detached
   workers, caches completed repository/canonical-directory identities, and
   broadcasts a one-slot coalesced notification to each open host. Cloud rows
   never enqueue a local probe.
   - `RetryCompleted` removes only completed/unavailable cache entries. A probe
   that is queued or stuck in a mount remains represented by a nil entry and is
   not duplicated when Command Center reopens. Package tests block an injected
   resolver to prove open-path responsiveness, exactly four concurrent workers,
   cwd de-duplication, Cloud exclusion, completed retry, pending retention, and
   coalesced notifications. The race-enabled focused suite also passes.
   - both hosts consume completions only through their Bubble Tea event loop.
   The in-session Tea host uses its existing Program sender (the analogue of
   Rust `AppEventSender`), validates the retained group/subscription identity,
   refreshes the snapshot, and rearms one waiter; close cancels that waiter.
   The standalone `codex agents` host uses a cancellable command waiter and
   closes it on every exit and runner error. Neither worker goroutine mutates a
   Bubble Tea model.
   - the existing real Git worktree tests now assert the asynchronous boundary.
   New Tea integration builds primary and linked checkouts, verifies both saved
   cwd headings are initially visible, delivers background notifications, then
   observes one primary-checkout group while the selected `linked` thread stays
   selected. Ten consecutive focused runs pass.
   - the first full Tea attempt exposed a test-only deadlock: returning the
   long-lived waiter beside an ordinary refresh let command-tree helpers execute
   it synchronously. The production Tea path now sends the background event
   through the attached Program sender and detached models acquire no blocking
   command. The exact coalesced-refresh and current-archive regressions pass,
   followed by complete agents_overview (0.706s), Tea (43.482s), and standalone
   AgentsDashboard (0.403s) suites.
   - final gates pass: all `tui/...` packages (agents_overview 0.782s, Tea
   43.486s), `go vet -p 1 ./...`, Python harness 61/61, `py_compile`, focused
   gofmt, and `git diff --check`. No stable live CLI scenario can seed the
   required pre-existing local session inventory without mutating user history,
   so the deterministic real-Git package/Tea integration is the dynamic gate
   for this state transition. A final required Codex Go 1.1.1 build produced
   the CLI and every packaged helper after the documentation update.
46. **`fd` exploration summaries now distinguish operands from option values**
   - upstream Rust commit `ad0ab3d832` replaces the fixed `fd` skip list with
   a positional-operand scanner whose value predicate understands long depth
   aliases, grouped short switches, attached values, and the `--` boundary.
   Go previously summarized
   `fd --max-depth 1 --type f -e py . repro/scripts` as `Search 1 in .`.
   - `update/plan_2026_11_29_ad0ab3d832.md` freezes Go `6df2cd6c5c`, Rust
   `57b493a648`, the target commit, dirty-worktree boundary, and all eight Rust
   parser examples. No pull, reset, clean, commit, or push was performed.
   - failure-first shell regressions caught six mismatches: values for `-Hd`,
   `-d`, long depth options, and their aliases leaked into positional slots,
   while a dash-prefixed query after `--` disappeared. The already-correct
   `-Hemd 1` case proved that attached extension `md` must leave `1`
   positional, unlike `-Hd 1`.
   - the shared operand scanner now accepts an internal value predicate while
   preserving its existing map-based callers. The `fd` predicate mirrors
   Rust's exact long option set and grouped-short prefix stripping. It retains
   `--option=value`, connector trimming, path shortening, and one-operand list
   semantics.
   - a Tea regression drives the real command-execution item through start and
   completion and verifies an `Explored` history cell containing
   `Search . in scripts`. It initially failed with `Search 1 in .`, so the
   behavioral difference is frozen at both parser and terminal surfaces.
   - focused shell/Tea tests, the complete `shell` package, all `tui/...`
   packages (Tea 43.596s), and `go vet -p 1 ./...` pass. A required Codex Go
   1.1.1 build produced the CLI and every packaged helper after the product
   edit. The checked-out Rust source and patch are the static oracle; a local
   Rust test build is separately blocked during Cargo dependency fetch because
   `rusty_v8` exceeds the Windows path limit, and is not claimed as a Rust test
   result.
47. **Thread replay now restores reasoning effort without consuming a live
   Max/Ultra transition** - upstream Rust commit `fd95d89146` establishes each
   replayed settings tier as the composer's baseline so historical updates do
   not leave the passive footer on an older effort. Go previously replaced
   `State.ReasoningEffort` directly and had no effort-animation state at all;
   replay was accidentally static, but live updates also lacked Rust's outgoing
   status-frame behavior and Ultra prompt glyph.
   - `update/plan_2026_11_29_fd95d89146.md` freezes Go `6df2cd6c5c`, Rust
   `57b493a648`, target commit, dirty-worktree boundary, replay/live/prompt/
   visibility/motion/provider contracts, and the deliberately bounded visual
   scope. No pull, reset, clean, commit, or push was performed.
   - failure-first coverage initially could not compile because Go had no
   replay field, effort tier, transition, or lifecycle duration. After the base
   state machine passed, two stronger cases still failed: a local Ultra-to-Max
   state update immediately painted `max`, and a transition hidden behind a
   modal expired before it was visible. The final design captures the cached
   previous native `StatusLine` and starts its clock only in the real status
   section paint.
   - replay/snapshot settings now establish an active effort baseline and clear
   pending effects; zero-value remote notifications remain live. Resume and
   thread-switch response settings use the baseline path already shared by
   those flows. A thread reset drops tier/observation/transition state.
   - a live Max/Ultra change immediately updates authoritative state and the
   prompt (`»` for Ultra, `›` for Max/default), while the first passive footer
   retains the outgoing native line. The bounded 2.5-second sequence then uses
   a centered tier label before restoring the current line. Reduced motion or
   `effects.effort = false` applies the new line immediately. Provider/extension
   ownership cancels native transition state in both directions.
   - frame demand exists only while the passive footer can show the transition;
   pickers and replacement views pause it, so their layout probes do not start
   or consume the animation. The full earlier Wave/Aurora/Pulse composer canvas
   is not claimed here; the target commit's replay/live observable contract is.
   - focused replay/live/local/motion/visibility coverage passes in 0.127s.
   Complete Tea passes in 43.378s and all `tui/...` packages pass with Tea at
   43.490s. `go vet -p 1 ./...`, focused `gofmt -l`, and
   `git diff --check` pass; the diff check emits only pre-existing line-ending
   notices. The final Codex Go 1.1.1 build produces the CLI and every packaged
   helper after the documentation update.
48. **A terminal focus gain no longer risks dropping an in-flight sidebar
   click** - upstream Rust commit `b420c7ca54` retains the captured sidebar
   press when a terminal reports focus between mouse-down and mouse-up. Go's
   existing top-level `FocusMsg` handler already preserved `sidebarPress`, but
   that equivalence had no regression covering the real event route.
   - `update/plan_2026_11_29_b420c7ca54.md` freezes Go `6df2cd6c5c`, Rust
   `57b493a648`, the target commit, dirty-worktree boundary, and the exact
   press/focus/release/confirmation contract. No pull, reset, clean, commit, or
   push was performed.
   - `TestSidebarCloseClickSurvivesTerminalFocusGainLikeRust` drives
   `Model.Update` for all three events against the painted close cell. The side
   chat carries retained history, so a successful matching release must open
   `sideTabCloseModalID` for that precise thread rather than merely mutate a
   tab list.
   - the regression asserts the close target is captured by the down event,
   remains captured after `bubbletea.FocusMsg{}`, is consumed by mouse-up, and
   produces the discard confirmation. After one test-fixture import correction
   it passed in 0.157s with no product-code change, proving Go was already
   behaviorally equivalent rather than requiring a synthetic implementation.
   The final focused pattern passes in 0.227s, complete Tea in 43.783s, and all
   `tui/...` packages pass with Tea at 43.395s; `go vet -p 1 ./...` also exits
   zero. Focused gofmt and diff checks pass; the latter emits only the existing
   line-ending notice. A final Codex Go 1.1.1 build is run after this record.
49. **Background commands remain visible and accept late results after their
   launching turn ends** - upstream Rust commit `ad07f04e47` commits every
   unified-exec startup, keeps the process alive across turn teardown, and
   replaces its original transcript member when the exit arrives later. Go
   previously hid Unknown startup actions, marked an exploring startup failed
   on interruption, and appended a second completion row after the active
   `ExecCell` had been flushed.
   - `update/plan_2026_11_29_ad07f04e47.md` freezes Go `4ac2a6f3c1`, Rust
   `57b493a648`, the target commit, dirty-worktree boundary, and the visibility,
   late-result, side-snapshot, native-scrollback, clear, and thread-reset
   contracts. No pull, reset, clean, commit, or push was performed.
   - failure-first Tea coverage observed no history row for an Unknown startup,
   an interrupted exploring startup rewritten as exit status 1, and no parked
   side launch. The first lifecycle correction exposed the deeper ownership
   gap: a later exploring completion still appended a second row after the
   interruption notice.
   - startup events now always commit a row; only nonstandard unified-exec
   interactions remain status-only. Each unfinished startup retains the
   committed `ExecCell` group by call/activity ID when the active group flushes.
   Its own completion replaces the matching row and group member after later
   assistant output, completion metadata, or interruption notices.
   - ordinary turn failure and interruption no longer synthesize failures for
   unified-exec startup processes. Parked side snapshots likewise replace the
   activity row by ID. Native terminal scrollback says `Started`, while an
   owned repaintable transcript retains `Running`.
   - stale-index safety is explicit: if the original transcript was cleared,
   the result appends without overwriting new content. A real thread reset
   clears retained background-command groups and active exec state, while
   side-pane snapshots keep their own rows until reopened.
   - the new core cases pass 20 consecutive runs, race-enabled cases pass five
   runs, and unified-exec plus thread-reset cases pass ten runs. Complete
   `tui/exec_cell`, Tea (66.828s), and all `tui/...` packages pass, with Tea at
   67.408s in the full TUI gate. Full-repository `go vet -p 1 ./...` also
   passes; focused formatting/diff/Rust patch checks and the final required
   build complete the delivery gate.
50. **Streaming output keeps an interrupt affordance without inventing one for
   non-interruptible states** - upstream Rust commit `58b14699ec` moves the
   configured interrupt shortcut into the passive composer footer while the
   assistant stream hides Working, keeps whitespace-only output from hiding
   the row, and restores Working after an unphased message finishes before its
   turn. Go previously hid Working for every nonempty delta, left only the
   ordinary shortcut/queue footer, and kept an unphased completion hidden.
   - `update/plan_2026_11_29_58b14699ec.md` freezes Go `4ac2a6f3c1`, Rust
   `57b493a648`, target commit, dirty-worktree boundary, and the whitespace,
   footer, Vim, slash-command, pending/offline, phase, and narrow-width
   contracts. No pull, reset, clean, commit, or push was performed.
   - failure-first tests observed all four material gaps: whitespace hid the
   row, empty/drafted/Vim footers omitted interrupt guidance, and unphased
   completion did not restore Working.
   - Go now keeps whitespace in transcript source but hides Working only for
   visible text. The footer reads the resolved `chat.interrupt_turn` binding
   and displays it only when a running online assistant stream owns the hidden
   status surface and no steer is pending. A draft keeps queue guidance first;
   the existing whole-hint width fitter therefore drops interrupt first on a
   one-row narrow footer.
   - Vim insert reports `esc twice to interrupt`, Vim normal reports one Esc,
   and `/agents`/`/subagents` suppress only an Escape interrupt hint. Go has no
   paced stream-line queue, so unphased item completion is its equivalent
   drained boundary and restores Working; explicit final-answer behavior is
   intentionally unchanged.
   - core cases pass 20 consecutive runs, race-enabled cases pass ten, and the
   related Working/status/partial-answer/phase/streaming set passes ten runs.
   Complete Tea (49.562s), all `tui/...` packages (Tea 58.146s), and full-repo
   `go vet -p 1 ./...` pass. Formatting, diff/Rust patch checks, and the final
   required build complete the delivery gate.
51. **Targetless subagent waits now report their real lifecycle status** -
   upstream Rust commit `5148e3d642` distinguishes a wait with no receiver IDs
   and no agent states from a wait over known agents. Go previously painted
   `Waiting for agents` at start and `Finished waiting` plus `No agents
   completed yet` for every terminal outcome.
   - `update/plan_2026_11_29_5148e3d642.md` freezes Go `4ac2a6f3c1`, Rust
   `57b493a648`, target commit, dirty-worktree boundary, and the precise empty
   receiver/state predicate. No pull, reset, clean, commit, or push was
   performed.
   - failure-first evidence is preserved in the replaced unit and live Tea
   expectations: completed targetless waits used the generic finished title
   and an invented empty-state child, while failure and interruption were
   indistinguishable from success.
   - the shared history-cell renderer now maps targetless `inProgress`,
   `completed`, `failed`, and `interrupted` states to `Waiting`, `Waited`,
   `Failed to wait`, and `Interrupted`, respectively. This branch emits no
   detail line; waits with receiver IDs or agent states keep their existing
   summaries and sorted state details.
   - Tea integration covers every terminal title and the real start/completion
   event path. Rust appends one history cell for each live notification, so Go
   deliberately retains `Waiting` followed by `Waited` rather than replacing
   the start row. The tests also reject all three obsolete targetless phrases.
   - focused history-cell and Tea regressions pass 20 consecutive runs, and
   the race-enabled targetless-wait cases pass ten. Complete history-cell and
   Tea packages pass (Tea `59.287s`); all `tui/...` packages pass with Tea at
   `60.456s`. Full-repository `go vet -p 1 ./...` passes. Focused formatting,
   Go/Rust patch checks, and the final required build complete the delivery
   gate.
52. **Command Center shortcut hints now match the pane and editor that own
   input** - upstream Rust commit `1d05b9851c` stops advertising dashboard
   actions while the conversation is focused or a search/rename editor owns
   those keys. Go previously left active header/footer hints visible in an
   unfocused dock, swallowed every non-text search action, and treated all
   rename keys as editor input.
   - `update/plan_2026_11_29_1d05b9851c.md` freezes Go `4ac2a6f3c1`, Rust
   `57b493a648`, the target commit, dirty-worktree boundary, focus/input
   contract, failure evidence, implementation scope, and gates. No pull,
   reset, clean, commit, or push was performed.
   - failure-first Tea regressions observed action hints instead of a focus
   binding in the unfocused dock, a printable custom `x open` during search,
   swallowed `ctrl-a` grouping, and a rename cursor that ignored editor-owned
   `ctrl-a`. Standalone initially ignored the custom accept hint entirely.
   - the shared view now has active/focusable/inactive hint state. Tea resolves
   the real `global.open_agents` binding, including the implicit leader chord,
   and an unfocused dock renders only `focus Command Center`; active hints
   return with center focus.
   - header grouping/filter and footer accept/cancel/action hints are gated by
   help, lifecycle blocking, editing state, and real key ownership. Search
   consumes printable input but lets non-printable actions through. Rename
   preserves list accept/cancel precedence, Vim insert Escape, editor bindings,
   and non-editor agent actions.
   - both the in-session and standalone hosts now resolve and execute custom
   list accept/cancel bindings. A printable accept opens while browsing but
   edits search/rename text, so rendered guidance and runtime behavior cannot
   diverge.
   - focused Tea/standalone contracts pass 20 consecutive runs and their
   race-enabled forms pass five. Complete agents_overview (`0.875s`), Tea
   (`44.034s`), and app (`50.928s`) packages pass; all `tui/...` packages pass
   with Tea at `48.904s`. Full-repository vet, focused gofmt, Go/Rust diff
   checks, and the final required build close the delivery gate.
53. **Sidebar shortcut hints now follow the pane that actually owns input** -
   upstream Rust commit `dbb9b2e31e` hides keyboard-only chooser, document,
   path, and watch-reader actions while the conversation is focused. Go
   previously advertised those inactive actions, did not focus the full-path
   body on a plain click, and gave watch-only readers no pager footer.
   - `update/plan_2026_11_29_dbb9b2e31e.md` freezes Go `4ac2a6f3c1`, Rust
   `57b493a648`, the target commit, dirty-worktree boundary, failure evidence,
   focus/button/pager contracts, implementation, and validation. The historic
   `parity.json` baseline remains unchanged; no repository-wide parity claim,
   pull, reset, clean, commit, or push was made.
   - failure-first tests caught all four material gaps: unfocused chooser
   actions displaced the focus cue, a full-path body click stayed parked,
   unfocused document/path panes advertised owned keys, and watch-only readers
   had neither a focus-aware footer nor direct configured pager hints.
   - sidebar footers now model active, focusable, and inactive ownership. They
   resolve the configured focus-sidebar binding (including the implicit leader
   chord), hide keyboard-only hints when parked, and keep valid mouse buttons
   clickable. A missing button key produces a label-only target rather than an
   invented shortcut; Back/status controls retain narrow-pane priority.
   - document navigation and labels prefer configured pager bindings. A
   watch-only reader reserves a footer row, uses the first usable single-key
   pager binding, and shows read/find/select only while focused. Its Escape
   heading is likewise limited to active reading mode.
   - full-path Back returns to the chooser without closing it. A plain primary
   press in the path body focuses the sidebar before generic press capture,
   while modified and middle presses remain inert.
   - the focused cases pass 20 consecutive runs, the expanded sidebar suite
   passes in `1.820s`, and five race-enabled runs pass in `12.174s`. Complete
   Tea passes in `56.514s`; all `tui/...` packages pass with Tea at `57.532s`.
   Full-repository vet, focused formatting/diff checks, the Rust patch check,
   and the final required build complete the delivery gate.
54. **Executor plugin settings now preserve installation scope while thread
   choices remain global** - upstream Rust commit `963d4f5717` lets every
   selected executor list and enable or disable its own plugin installations.
   Go previously had no `EnvironmentConfig.plugins` carrier and applied one
   thread-wide map to every V2 catalog location, so executor-only opt-ins were
   invisible and one opt-out could suppress every copy.
   - `update/plan_2026_11_30_963d4f5717.md` freezes Go `4ac2a6f3c1`, Rust
   `57b493a648`, the target commit, dirty-worktree boundary, historical parity
   baseline, failure evidence, full precedence/mixed-source contract, and
   validation. No pull, reset, clean, commit, or push was performed.
   - failure-first tests could not compile because Go lacked executor plugin
   configuration, installation-level enablement states, and a combined catalog
   policy. The existing code also picked the first executor MCP location
   without consulting the attachment that owned it.
   - a named executor entry now lists only that installation and inherits its
   local default; `_default` alone lists nothing. Thread explicit/default
   settings win across environments, while executor opt-outs and invalid
   entries stay installation-scoped. Marketplace filtering covers the combined
   ID set without letting executors reintroduce a filtered thread ID.
   - cloud membership can authorize an unlisted executor copy; executor-only
   logical plugins retain the upstream all-location listing rule. MCP uses the
   first enabled copy, and V2 skills plus cleanup hooks consume the same frozen
   per-step installation map.
   - thread configuration and `disabledPluginIds` suppress local and remote
   identities. Executor connector metadata augments canonical Apps exclusion:
   a disabled secondary does not erase a shared connector owned first by an
   enabled plugin, but still hides its unique connector.
   - focused plugin and appserver cases pass 20 runs, including remote identity
   MCP and canonical connector ownership; their race-enabled forms pass five.
   Complete plugin (`3.104s`) and appserver (`278.019s`) pass.
   Full-repository vet, focused formatting/diff checks, the Rust patch check,
   and the final required build complete the delivery gate.
55. **Sidebar pointer routing now treats the shortcut HUD as a full-frame input
   owner** - upstream Rust commit `2a3f7da445` extracts sidebar hit testing and
   press tracking into `sidebar_input.rs` while preserving ordering, painted
   state, and matching press/release semantics. Static inspection showed the
   move itself was mostly structural, but dynamic mapping found one Go gap:
   the split workspace painted the HUD recursively inside its focused sub-pane
   and did not protect the covered sidebar cells from pointer routing.
   - `update/plan_2026_11_30_2a3f7da445.md` freezes Go `4ac2a6f3c1`, Rust
   `57b493a648`, the target commit, dirty-worktree boundary, historical parity
   baseline, five observable contracts, failure evidence, implementation, and
   validation. No pull, reset, clean, commit, or push was performed.
   - failure-first coverage observed a HUD right edge at column 97 rather than
   the terminal-frame edge at 118. The earlier event probe also captured a
   chooser row under the guide, proving that visual ownership and pointer
   ownership could diverge.
   - recursive focused-pane rendering now omits the guide. The completed split
   frame receives one right-aligned overlay and publishes its exact cell
   rectangle. Every outer frame clears that rectangle first, so a hidden HUD
   cannot leave an invisible input shield.
   - non-wheel pointer events inside the guide cancel its pending chord/menu
   on press and never reach sidebar controls. Wheel events skip the sidebar but
   remain available to later generic scrolling, matching Rust's event order.
   - the new HUD routing and stale-area cases pass 20 runs; the expanded
   press/row/footer/document/subagent/HUD matrix passes 20 runs, and five
   race-enabled runs pass. Broad Sidebar/KeyChordHUD/QuickDial coverage also
   passes. Complete Tea passes in `43.896s`; all TUI packages pass with Tea at
   `43.829s`. A wider race selector exposed only the pre-existing unsynchronized
   `SidebarDocument*Primary` test-fixture polling; the exact changed-path race
   set passes five times in `2.916s`. Full-repository vet, formatting, patch,
   and final build gates close the batch.
56. **Sidebar chooser actions now resolve only the row the user actually saw**
   - upstream Rust commit `57a49fc013` separates chooser decoding from action
   execution and validates visibility, painted state, and agent selectability
   before resolving an Open target. Go previously let Enter open a
   wheel-hidden selection, let async refresh retarget a painted numeric index,
   treated provisional/Starting subagents as selectable, and let focused
   chooser paste edit the parent composer.
   - `update/plan_2026_11_30_57a49fc013.md` freezes Go `4ac2a6f3c1`, Rust
   `57b493a648`, the target commit, dirty-worktree boundary, historical parity
   baseline, exact observable contracts, failure evidence, implementation, and
   gates. No pull, reset, clean, commit, or push was performed.
   - failure-first tests observed a hidden New chat row starting a conversation,
   painted `saved-a` becoming `saved-b` before keyboard or pointer activation,
   Down selecting an unconfirmed agent, and bracketed paste changing the
   hidden parent draft to `keep draft injected`.
   - every painted chooser frame now records a semantic selection and row-map
   revision. Keyboard Open rejects hidden or genuinely retargeted selections,
   but still permits fast navigation before repaint and unrelated revisions
   that preserve the selected target. Invalid Open installs no held-key guard.
   - press/release capture carries the full semantic input state: chooser row
   mapping and scroll, file-path visibility/scroll, ordered chat/document tab
   IDs, and the selected tab. A refresh cannot reuse terminal coordinates for
   a different row, footer, or tab. Failure-first coverage observed a replaced
   second tab incorrectly activating `side-3`, and an Open-footer release
   opening `saved-07` after the viewport had scrolled.
   Agent rows now
   distinguish live provisional membership from backend-confirmed ancestry;
   provisional and Starting rows stay visible and dim but are skipped by
   navigation and expose neither pointer nor footer Open actions.
   - focused sidebar paste is routed before any composer handler. The chooser
   consumes it; a document Find editor receives normalized, 4 KiB-bounded,
   grapheme-safe pasted text and refreshes its matches, while other document
   states consume it unchanged. A parked chooser remains unhandled so the
   visible main composer still owns paste. Failure-first coverage caught the
   document query remaining empty after the initial ownership fix.
   - new contracts pass 20 runs and their exact race forms pass five, including
   tab/footer-retarget capture, document Find paste, newline normalization,
   and truncation boundaries. The expanded chooser/agent/press/HUD/file/footer/mouse
   matrix passes 20 runs in
   `3.841s`. Complete Tea passes after the final fix in `44.332s`; all
   `tui/...` packages pass with Tea at `43.681s`. Full-repository vet, focused
   gofmt, Go/Rust diff checks, and the final required build complete the
   delivery gate. A first race link
   was blocked by a 168.5 GiB regenerable Go cache exhausting C:; after
   `go clean -cache`, the unchanged exact race set passed.
57. **The sidebar can be hidden and restored without forgetting what it held**
   - upstream Rust commit `06023b038f` adds a trailing `›` to the expanded tab
   strip and a right-aligned `‹` above the collapsed conversation. Go previously
   had neither pointer target and its keyboard hide path represented hiding as
   closing/deactivating content.
   - `update/plan_2026_11_30_06023b038f.md` freezes Go `4ac2a6f3c1`, Rust
   `57b493a648`, the target commit, dirty-worktree boundary, historical parity
   baseline, six observable contracts, failure-first evidence, implementation,
   and gates. No pull, reset, clean, commit, or push was performed.
   - failure-first coverage first observed an expanded strip with only `+`.
   Stronger cases then found a double-offset inset target, an unreserved restore
   row, identical hidden/visible pointer snapshots, and no restore target at the
   upstream 99-column boundary. Static comparison corrected the inset premise:
   Rust suppresses sidebar restore inside a caller-owned conversation rect.
   - the strip now budgets and paints `+` followed by `›`; hover and hit testing
   use the same spans. A matched primary click sets explicit hidden state,
   returns chat focus to its parent, and retains the exact side chat, document,
   watch reader, or chooser. The keyboard hide test now asserts the same retained
   object instead of expecting `activeSide` to disappear.
   - `‹` owns one row above the transcript, so viewport height, disclosure hit
   rows, and image geometry remain aligned. It appears for hidden content and
   for retained visible content that cannot form the 100-column split. It is
   absent on inline screens, caller insets, overlays, modal/query/completion and
   full-screen transcript surfaces, offline state, review/external-writer mode,
   external editor, and sandbox setup.
   - chooser selection and wheel scroll, document tab/Find/reading position,
   side-chat identity, and parent/child transcript anchors survive the round
   trip. Pointer capture includes hidden state; middle clicks and stale releases
   stay inert, while both controls expose hover feedback.
   - old tab geometry now reserves both trailing controls. The pane-motion test
   helper measures terminal columns rather than UTF-8 byte offsets because the
   new `›` precedes the divider.
   - focused visibility contracts pass 20 runs and five race-enabled runs;
   keyboard hide passes 20 runs, and the full Sidebar regression set passes.
   Complete Tea passes in `43.668s`; full-repository vet and focused gofmt pass.
   Two initial full-TUI attempts each exposed a different suite-order timing case; the
   exact agents-navigation and transcript-disclosure tests both pass ten runs,
   so they are retained as independent flake evidence rather than folded into
   this product change. A third all-TUI run passes completely with Tea at
   `44.363s`; Go/Rust patch checks, unchanged historical `parity.json`, matching
   local/origin baselines, and the final Codex Go 1.1.1 build close the delivery
   gate.
58. **Unicode skill matching and slash popup activation now share their exact
   upstream contracts** - upstream Rust commit `f79875c21b` case-folds both
   sides of fuzzy comparisons and removes fuzzy-only slash activation. Go
   previously missed final sigma and long s, ranked only its surviving skill
   result, and opened an empty command popup for `/ſtatus` or `/zzz`.
   - `update/plan_2026_11_30_f79875c21b.md` freezes Go `4ac2a6f3c1`, Rust
   `57b493a648`, the target commit, dirty-worktree boundary, historical parity
   baseline, five observable contracts, failure evidence, implementation, and
   validation. No pull, reset, clean, commit, or push was performed.
   - `utils.FoldForMatch` and `utils.FuzzyMatch` reproduce Rust's simple fold
   then lowercase algorithm, original-rune indices, prefix/window scoring,
   `İ` expansion, sigma equivalence, long-s equivalence, and deliberate
   non-expansion of `ß` to `ss`.
   - both bottom-pane and Tea skill lists use that matcher. Folded exact and
   prefix tiers precede fuzzy results before usage, display-source, score,
   plugin rank, and name tie-breaks, so `tool-ος` correctly precedes
   `tool-οστ` for `tool-οσ`.
   - `CommandsForPopup` is now the single feature-gated popup inventory, with
   debug/apps exclusion and side-unavailable retention applied once.
   `MatchCommandName` supplies the exact-or-prefix rule to activation and both
   renderers. A non-empty query without a match closes the Tea popup, leaving
   Up/Down available for `/ſtatus\nexample` textarea navigation.
   - focused contracts pass 20 runs in each affected package and five combined
   race-enabled runs. Complete Tea passes in `43.789s`; all `tui/...` packages
   pass with Tea at `44.121s`; full-repository vet passes. A complete repository
   test run hit only the unrelated daemon manual-update timing case once; its
   exact test passed ten consecutive isolated runs in `0.810s`. Formatting,
   Go/Rust patch checks, unchanged `parity.json`, and the final required build
   close the batch.
59. **Streaming fence tracking now keeps quoted and unquoted code contexts
   separate** - upstream Rust commit `cc6d3e5867` fixes a quoted marker inside
   an unquoted fence prematurely exposing code to prose preview and table
   detection, and resets incremental fence state at an exact completed-block
   boundary.
   - `update/plan_2026_11_30_cc6d3e5867.md` freezes Go `4ac2a6f3c1`, Rust
   `57b493a648`, the target commit, dirty-worktree boundary, historical parity
   baseline, six observable contracts, failure evidence, implementation, and
   validation. No pull, reset, clean, baseline update, commit, or push was
   performed.
   - failure-first tests observed both quote directions closing early, a
   leading tab opening `FenceOther`, an exact completed boundary retaining the
   old quoted fence, and unfinished `let x = 1;` leaking into prose preview
   after a quoted marker appeared inside an unquoted Rust fence.
   - `tui.Fence` is now the canonical opener/closer value for the streaming
   tracker and Markdown unwrapper. It records quote identity and content kind,
   rejects four-space/tab-indented markers, and requires matching quote context,
   marker, minimum length, and empty closer suffix.
   - the table scanner resets on `sourceOffset <= completedSourceLen`, so a new
   top-level block starting exactly at the next delta implicitly ends stale
   quoted-fence state. Controller coverage fixes table-shaped code inside an
   unquoted fence and restores preview/table handling after adjacent quoted and
   unquoted fences.
   - seven focused contracts pass 20 runs and five race-enabled runs. Complete
   affected packages pass; Tea passes in `43.808s`, and every `tui/...` package
   passes with Tea at `43.708s`. Full-repository tests also pass, including Tea
   at `44.036s`; full-repository vet passes. Final formatting, patch, baseline,
   and packaged-build gates pass; the unchanged `parity.json` and matching
   local/origin baselines are recorded in the plan.
60. **Tmux Kitty pet animation now swaps frames without exposing the terminal
   underneath** - upstream Rust commit `9e51c745e2` alternates the ambient pet
   across two pane image IDs, defers deletion until its replacement is visible,
   and preserves virtual-placement cells through the fullscreen text pass. Go
   previously deleted and replaced one ID in place, reserved only two terminal
   pane slots, and let Bubble Tea clear the visible placeholder row before the
   next image pass.
   - `update/plan_2026_11_30_9e51c745e2.md` freezes Go `4ac2a6f3c1`, Rust
   `57b493a648`, target commit, dirty-worktree boundary, historical parity
   baseline, six observable contracts, failure evidence, implementation, and
   validation.
   - ambient tmux draws rotate pane slots 253 and 254. The old image survives
   the replacement payload and placeholder paint, then becomes deletable on
   the next frame; hide/disable deletes both IDs. Picker preview remains at
   255, and transcript images stop before 253. Direct Kitty and Sixel paths are
   unchanged.
   - owned fullscreen tmux frames with a following pet pass receive the exact
   Kitty Unicode placeholder cells in the renderer-only buffer. Logical view
   text, click/selection geometry, snapshots, and scrollback remain clean.
   A real Bubble Tea/ultraviolet diff-renderer regression proves the text pass
   no longer clears the visible pet cell before the image pass.
   - fork progress and shortcut-HUD frames suppress the pending pet pass and
   reserve no invisible cells, so their text remains visible. The focused Tea
   and pets contracts pass 20 runs and five race-enabled runs; complete pets,
   Tea, all TUI, and repository suites pass. Full-repository vet, formatting,
   Go/Rust patch and baseline checks, and the final required build close the
   delivery gate.
61. **Approval-only command completions now survive restart with their exact
   terminal status** - upstream Rust commit `6bf1e3e687` moves ownership of a
   proposed top-level command into the pending approval so rejection and
   approval failures are recorded before the turn terminates. Go previously
   emitted only a live decline, lost it from full history, and treated malformed
   responses as declined.
   - `update/plan_2026_11_30_6bf1e3e687.md` freezes Go `b0461a0fd0`, Rust
     `4999d8167b`, target commit, dirty-worktree boundary, historical parity
     baseline, static drift, failure evidence, implementation, and gates.
   - failure-first coverage observed zero persisted commands after restart and
     `declined` for a malformed response. A request-error extension also caught
     the command core winning the start race and publishing fabricated failure
     output when completion depended on the approval being the first opener.
   - terminal resolution now atomically claims the recorded start and dedupe
     state, persists the command plus turn/lifecycle metadata, then emits
     `item/completed`. Decline/cancel/deny are `declined`; malformed responses
     and request failures are `failed`; no process result is invented.
   - the four terminal cases pass 20 runs and five race-enabled runs. Existing
     decline/cancel/late-approval/subscriber/interrupt regressions pass. Complete
     appserver passes after final dedupe hardening in `251.448s`;
     full-repository vet, formatting, Go/Rust patch checks, and required builds
     close the batch. `parity.json` remains
     unchanged, and this focused batch is not committed or pushed.
62. **Unified-exec launch failures drain before manager shutdown** - upstream
   Rust commit `c8cb4e36ed` tracks detached failure publication so session
   shutdown cannot close persistence underneath a command completion. Go's
   router-owned turn worker already protected cold-restart history, but the
   reusable unified-exec manager returned from `Close` while a synchronous
   launch-failure sink was still paused and allowed later failures to publish.
   - `update/plan_2026_11_30_c8cb4e36ed.md` freezes Go `b0461a0fd0`, Rust
     `4999d8167b`, target commit, dirty-worktree boundary, static contract,
     failure-first evidence, implementation, and verification gates.
   - a manager-owned admission counter now registers each process-creation
     failure publication, seals new admission at `Close`, and drains writers
     that entered first. Local snapshot, local start, Windows sandbox start,
     and remote start all use the same lifetime boundary.
   - regression coverage proves concurrent closes wait, post-close failures
     publish nothing, and cold restart retains exactly one failed command in
     the interrupted turn with no process id, exit code `-1`, zero duration,
     and diagnostic output.
   - repeated focused and race runs, the wider unified-exec matrix, complete
     tool (`139.978s`) and appserver (`253.384s`) suites, full-repository vet,
     formatting, Go/Rust patch checks, and the required packaged build close
     the batch. `parity.json` remains unchanged; the batch is not committed or
     pushed.
63. **Interrupted command approvals retain one durable terminal item** -
    upstream Rust commit `30ffdd0619` moves a proposed command through pending
    review, accepted review, sandbox retry, and execution handoff under one
    owner. Go previously had no way to distinguish an accepted proposal
    abandoned before launch from one still awaiting the user, and could lose
    the live item at interruption or shutdown.
    - `update/plan_2026_11_30_30ffdd0619.md` freezes Go `b0461a0fd0`, Rust
      `4999d8167b`, the target commit, dirty-worktree boundary, historical
      parity baseline, static contract, failure-first evidence, implementation,
      and verification gates.
    - failure-first coverage observed an accepted-but-not-launched command end
      as `declined` instead of `failed`. Static review then caught an initially
      synchronous fix overpromising the later `005a57e890` ordering contract.
    - the proposal now owns its original item start from review through sandbox
      retries. Accepted review changes its interruption status to `failed`;
      the real launch hands completion to execution. Atomic completion claiming
      keeps approval resolution, interruption, and tool results from emitting
      duplicate starts or ends.
    - ordinary interruption claims remaining owners and launches detached
      durable publications without waiting on history I/O. Claim and drain
      admission share one lock sequence, while `Close()` seals admission and
      drains every registered write before closing persistence. This preserves
      `30ffdd0619` without importing `005a57e890`'s later requirement that the
      decline precede `turn/completed`.
    - cold-restart tests retain exactly one command with the original id and
      start time: pending interruption is `declined`, accepted-before-launch is
      `failed`, and neither invents output or an exit code. Sandbox retry keeps
      one start/end pair; direct shutdown waits for the saved completion.
    - the final blocking-publication contracts pass 20 runs in `45.208s` and
      five race-enabled runs in `49.973s`. Related approval/interruption/sandbox
      regressions pass; complete appserver passes in `413.380s`. Full vet,
      formatting, Go/Rust patch and HEAD checks pass. The repository-wide run
      passes product packages and exposes only a Windows temp cleanup flake
      (isolated 10x pass) plus deliberately unchanged historical parity pins
      behind current clean Rust HEAD; details and the final build are recorded
      in the focused plan.
