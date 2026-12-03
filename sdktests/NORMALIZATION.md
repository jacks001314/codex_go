# SDK event normalization rules

The parity runner records the raw TypeScript SDK event stream from each
implementation and compares the **observable contract**, not exact bytes.
Volatile or identity-bearing fields are normalized before comparison; every
rule below documents its reason, an example, and the field paths it applies
to. The implementation lives in `src/normalize.ts` (mapped placeholders keep
reference relationships between values, so two different IDs never collapse
into the same placeholder).

| # | Rule | Reason | Example | Field paths |
|---|---|---|---|---|
| 1 | UUID-like strings become stable mapped placeholders `<ID_n>` | Session/thread/item UUIDs differ between runs; the *relationship* between IDs is the contract, so each distinct UUID maps to one placeholder across the recording | `"8f7c4ac2-6141-42da-b4d5-7032a8e8df3b"` → `"<ID_1>"` (same value later → same placeholder) | any string matching `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$` |
| 2 | Keys ending `_id` or equal to `id` become mapped placeholders `<ID_n>` | Durable ids (threadId, turnId, item ids, request ids) are run-specific identities; the references between them are the contract | `"threadId": "th_abc"` → `"threadId": "<ID_2>"` | any object key ending `_id`, or the key `id` |
| 3 | RFC-3339 timestamps become `<TIMESTAMP>` | Wall-clock timestamps are not contract and differ across runs/machines | `"2025-08-10T03:12:26.500Z"` → `"<TIMESTAMP>"` | any string matching `^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}` |
| 4 | Absolute/session-temp paths become mapped placeholders `<PATH_n>` | Isolated `CODEX_HOME` and workspace copies use run-specific temp paths; the path topology is the contract | `"D:\\sdktests\\.tmp\\case-7\\a.txt"` → `"<PATH_1>"` | Windows drive paths (`^[A-Za-z]:[\\/]`) and paths containing `\sdktests\.tmp\` |
| 5 | Volatile numeric fields become `<KEY_UPPER>` | Durations, elapsed times and process exit codes vary run to run at the raw event layer; exit codes are asserted explicitly at the command-execution contract level instead (see below) | `"durationMs": 1234` → `"durationMs": "<DURATIONMS>"` | object keys `durationMs`, `duration_ms`, `elapsed_ms`, `exitCode` |
| 6 | `usage` objects become `<TOKEN_COUNT>` per key | Token usage counts vary with model response; presence of usage and its key set is the contract, not the counts | `"usage": {"input_tokens": 123}` → `"usage": {"input_tokens": "<TOKEN_COUNT>"}` | the `usage` object (all descendant keys) |

## Contract fields asserted outside raw normalization

Some observable fields are compared explicitly at the scenario-assertion level
even though the raw event layer normalizes them:

- **Command exit codes and statuses**: `expected.commandExecutions[]` asserts
  `status` and `exitCode` for every executed command
  (`src/compare.ts` `commandExecutions` comparison), so a Go/Rust exit-code
  difference fails the scenario despite rule 5 masking the raw field.
- **Completed item type sequences**: `expected.requiredCompletedItemTypes` /
  `forbiddenCompletedItemTypes` / `exactCompletedItemTypeCounts` assert the
  item surface.
- **Workspace side effects**: `expected.fileChanges` / `workspaceChanges` /
  `workspaceMutation` assert file-level outcomes.
- **Agent message text**: `expected.exactAgentMessages` /
  `structuredAgentMessages` / `agentMessageContracts` assert message content
  only where the scenario declares it; otherwise agent prose is compared via
  `agentMessageComparison` (structural, not byte-exact).

## Comparison-level tolerances

Normalization removes volatile *values*; the tolerances below decide which
*observations* participate in a comparison at all. Every one is a deliberate,
bounded exclusion with a reason, an example, and the field path or code site it
applies to. `compare_test.ts` asserts that the patterns listed here match the
constants in `src/compare.ts`, so a widened filter cannot drift away from this
document.

| # | Tolerance | Reason | Example | Field path / code site |
|---|---|---|---|---|
| 7 | Error items whose message contains `Under-development features enabled` or the string ``web_search_request` is deprecated`` are excluded from error-item symmetry | Both are informational notices that either implementation may print; counting them makes symmetry depend on warning wording rather than behaviour | Rust emits `item.completed{type: error, message: "Under-development features enabled: ..."}`, Go emits none | `events[].item.message` via `checkErrorItemSymmetry`; patterns in `nonActionableErrorPatterns` |
| 8 | A bare `error` event whose message matches `Reconnecting... N/M (` is dropped from the strict event-type sequence | Recoverable transport retries are timing-dependent; the retry's own events still have to match | `{"type": "error", "message": "Reconnecting... 1/5 (timeout)"}` | `events[].type == "error"` via `comparableEventTypes`, `recoverableReconnectPattern` |
| 9 | Under `eventSequenceComparison: "compaction-tolerant"`, a completed `error` item containing `Heads up: Long threads` is removed before comparing item and event sequences | Rust places this standalone warning differently across runs; the compaction itself is asserted by `requireRolloutCompaction` | `{"type": "item.completed", "item": {"type": "error", "message": "Heads up: Long threads may be compacted."}}` | `events[].item.type == "error"` via `withoutCompactionWarning` |
| 10 | Under `eventSequenceComparison: "semantic-tools"`, completed `agent_message`, `error`, `web_search`, and failed `file_change` items are excluded from the tool-sequence comparison | The scenario pins *tool* semantics; agent prose, warnings, and a tool failure the scenario asserts through `fileChanges` are compared elsewhere | Rust `web_search` item with no Go equivalent because the model did not search | `events[].item.type` in `checkItemTypeSequence` |
| 11 | `commandOutputComparison: "informational"` skips the cross-implementation command semantics check | The scenario lets each model choose commands; per-side lifecycle, uniqueness, and declared `commandExecutions[]` remain contractual | Two models run different searches for the same question | `checkCommandExecutionSemantics` |
| 12 | `commandOutputComparison: "status-exit-code"` compares only `status` and `exitCode` per command | Output text legitimately differs (ordering, absolute paths); the exit contract is what the scenario pins | `Write-Output A; Write-Output B` vs the same commands reordered | `commandExecutions[].status/exitCode` |
| 13 | `commandOutputComparison: "unordered"` / `"parallel-prefix-unordered"` sort commands before comparing | Concurrent tool calls complete in nondeterministic order; only the first two are reordered for the parallel variant | Two independent reads finishing in either order | `commandExecutions[]` via `normalizeCommandOrder` |
| 14 | `agentMessageComparison: "final-per-turn"` compares only the final agent message of each turn | Models may emit several narration messages; the scenario asserts one closing message per turn | Turn emits `WARN` then `DONE`; only `DONE` is compared | `agent_message` items via `finalAgentMessagesByTurn` |
| 15 | Deprecated singular `exactAgentMessage` is read as a one-entry `exactAgentMessages` array | Older scenarios used the singular key; reading it keeps them comparable instead of silently unasserted | `"exactAgentMessage": "DONE"` | `expected.exactAgentMessage` via `legacyExactMessages` |
| 16 | `workspaceAlternatives` racing groups are validated per implementation and excluded from the cross-implementation diff | Which concurrent writer wins is scheduling noise; each side must apply exactly one member | Rust writes `branch-a.txt`, Go writes `branch-b.txt` | `workspace.after` via `checkWorkspaceAlternatives` (see README) |
| 17 | `compareWorkspacePaths` narrows the cross-implementation workspace diff to the listed paths | A scenario that also touches tool caches or unrelated fixture files pins the few paths it is about; per-side outcomes are still asserted by `workspaceChanges` / `workspaceRequiredPaths` | Only `src/app.ts` is diffed while both sides also rewrite a lock file | `workspace.after` via `checkWorkspaceSideEffects` |

Tolerances 11-14 are selected per scenario through `expected.commandOutputComparison`
and `expected.agentMessageComparison`; a scenario that needs byte-exact output
simply omits the mode.

## Comparison modes

`expected.eventSequenceComparison` selects how strictly event sequences are
compared (`strict`, `semantic-tools`, `model-selected-tools`,
`compaction-tolerant`); `expected.commandOutputComparison` selects the command
output comparison mode. Scenario authors choose the mode that matches the
contract being pinned, mirroring the djalign principle that the comparison
target is the observable contract, not byte-for-byte output.
