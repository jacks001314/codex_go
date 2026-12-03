# Codex SDK Parity Tests

This project drives Rust Codex and codex_go through the same local TypeScript SDK.
It records raw SDK event streams, normalizes volatile fields, and compares the
observable contract rather than exact model prose.

The normalization rules (why each volatile field is masked, with examples and
field paths) are documented in [`NORMALIZATION.md`](NORMALIZATION.md).

Build the Go CLI with its adjacent Code Mode host before live tool or lifecycle
scenarios. The release build script emits both binaries into the same directory:

```powershell
.\scripts\build.ps1 -Output sdktests\.tmp\bin\codex-go.exe -CGO off
```

Passing a standalone `codex-go.exe` without `codex-code-mode-host.exe` beside it
causes Code Mode to fail closed and invalidates tool/resume results.

The Rust binary needs the same treatment: `codex.exe` resolves
`codex-code-mode-host.exe` next to itself, and a host built from a different
revision fails at the gRPC handshake ("code-mode host transport failed"). Point
`--rust` at a bundle that ships both binaries, for example
`~/.codex/packages/app-server-daemon/releases/<version>-x86_64-pc-windows-msvc/bin/codex.exe`.

Run a minimal live smoke:

```powershell
npm --prefix sdktests run test:smoke -- --rust <rust-codex> --go <go-codex.exe> --sdk D:\qax\reagent\dev\git\codex\sdk\typescript
```

By default each side runs against its own user configuration: Rust copies
`~/.codex`, while Go copies `~/.gcode` when that directory exists (otherwise it
falls back to `~/.codex`). Pass `--rust-home` or `--go-home` to override either
side. `run-manifest.json` records both source homes, each side's model/provider
defaults, `modelProviderMatch`, and `toolSurfaceMatch` (MCP server and plugin
table counts), so a run whose two homes configure different models or different
tool inventories is visible instead of silently comparing different backends.
The same surface was captured from live request bodies: `~/.codex` sent 3 MCP
servers/5 plugin tables and 12 tools, while `~/.gcode` sent none and 8 tools.

Platform-specific shell commands live in `src/platform/linux.ts` and
`src/platform/windows.ts`. Common prompts, schemas, and observable contracts
remain in `src/scenarios.ts`. The live runner records the selected platform
suite and scenario variant in `run-manifest.json`; an explicit mismatched
`--platform linux|windows` is rejected.

Linux example:

```sh
npm --prefix sdktests run test:parity -- --platform linux --scenario workspace-structured-read --rust /usr/local/bin/codex --go /path/to/codex-go --sdk /path/to/codex/sdk/typescript
```

Replay the latest saved artifact without another model call:

```powershell
npm --prefix sdktests run report
```

Replay the whole saved matrix without another model call. The matrix re-compares
the newest artifact of every scenario and writes
`artifacts/matrix/<stamp>-matrix/{matrix.json,matrix.md}` with per-scenario
status, classification, the first mismatch, and the command that reproduces the
live run. It exits 1 when any scenario is a behaviour mismatch and 2 when only
infrastructure failures remain. Three kinds of artifact are listed as skipped
instead of compared: raw app-server protocol audits (`driver:
raw-app-server-jsonrpc`, compared by their own scripts), incomplete recordings
that are missing one side, and paired recordings whose `run-manifest.json` has no
`scenario.expected` contract - comparing those would fall back to default
expectations and could report a pass the scenario never asserted:

```powershell
npm --prefix sdktests run report:matrix
npm --prefix sdktests run report:matrix -- --every
npm --prefix sdktests run report:matrix -- --scenario resume-concurrent-nonoverlap
```

`--every` also re-compares superseded artifacts, and `--scenario` narrows the
matrix to one scenario. The summary also reports scenario coverage: an approved
scenario with no paired recording has no parity evidence and is listed under
"Approved scenarios without a paired recording", while opt-in scenarios are
counted separately.

Each row also checks whether the recording ran against the `expected` block that
`scenarios.ts` declares now. A recording made before the contract changed (for
example before `workspaceAlternatives` was added) says nothing about the current
contract, so it is listed under "Recorded under an earlier scenario contract"
with the differing keys and must be re-recorded before it is cited as parity.

The timeout budget counts as part of that contract, because a run recorded under
a shorter budget can fail by timing out where the declared budget would not.
`run-manifest.json` records `scenario.timeoutMs` and each turn override, and a
changed budget is reported as a `timeoutMs` diff. Recordings made before the
field existed are compared on their `expected` block only, so legacy artifacts
are not all reported as drifted at once.

Each row records whether its classification was derived from the checks or taken
from a scenario `mismatchClassification` hint; hinted rows are marked `(hint)` and
listed under "Labels declared by scenario hints", because the hint overrides the
derived finding and is an author claim rather than evidence.

Each row also carries evidence flags, so a stale green cannot be read as current
parity. The report compares what the recording captured against today's pinned
inputs: the SDK `dist/index.js` hash on disk, the `rustBaseline` in
`parity.json`, and the pinned `rustE2EBinary.sha256`. Rows recorded with another
SDK dist or another parity baseline are listed under "Recorded against different
inputs", and the totals count rows whose Rust binary is not the pinned one and
rows with no recorded SDK evidence.

A Rust binary hash identifies the build that ran, not the source: Rust rebuilds
the same tree to different bytes. So an unchanged `version` with another
`sha256` is a rebuild of the pinned code, while another `version` is a different
baseline. The report groups unpinned rows by the binary that produced them under
"Recordings not produced by the pinned Rust binary", labels each group `rebuild`
or `other baseline`, and prints the same grouping as a warning. Every row saved
in this repository is currently unpinned: 43 rows ran the packaged
`codex-cli 0.172.0` release (`3f42b12274b3`) and 1 ran a local debug rebuild of
`codex-cli 0.0.0` (`557fa8579ce0`), and both hashes differ from the pinned
`3c5ba9285bdc`. Treat those passes as evidence about the build that ran, not as
parity against the pinned baseline.

Pass `--require-pinned-baseline` to make that condition fatal: the matrix exits
3 when any row was recorded with a Rust binary other than the pinned one, so an
unattended run cannot report success on unpinned evidence. Exit codes stay
ordered by severity, so a behaviour mismatch still exits 1 and an infrastructure
failure 2.

The comparator also enforces a request-body invariant that came out of a real
defect: a custom tool call output is a content-part array, and each part carries
one payload field - `input_text` needs `text`, `input_image` needs `image_url`,
`input_audio` needs `audio_url`. A bare `{"type":"input_text"}` part leaves the
shape incomplete: the provider answers HTTP 200 and then closes the stream before
`response.completed`, so the turn dies for a reason no event explains. Go dropped the
empty value in two places: the remote code-mode provider built the part map with
the `text` field only when it was non-empty, and `codemode.ContentItem` carried
`omitempty` payload fields, so an empty value disappeared from the JSON entirely.
Both now emit `{"type":"input_text","text":""}` like Rust. The check inspects whichever
implementation dumps its request bodies, and `command-empty-output` reports
`go: tool output parts carry required fields` naming the offending part. It runs
before the outcome check, because a malformed payload explains a failed process
and should not be reported as a bare `process completed` error.

A check detail can be an entire stderr transcript - that same failure embedded a
350 KB request dump in its error message - so `matrix.md` keeps the opening of
each first mismatch and states how many characters remain. `matrix.json` and the
artifact keep the full text; the summary stays readable and points at them.

Protocol-audit artifacts are judged by their own scripts, so `report
--artifact <audit-dir>` refuses them instead of overwriting their
`comparison.json`. A single-artifact `report` also warns when the artifact has no
`scenario.expected` contract, because that comparison falls back to default
expectations.

Run the model-free raw app-server paginated fork audit. This is a protocol
audit rather than an SDK parity scenario because the TypeScript SDK does not
expose `thread/fork`:

```powershell
npm --prefix sdktests run test:raw:fork -- --rust <rust-codex> --go <go-codex.exe>
```

Run the model-free raw app-server `thread/goal/*` protocol audit (goal set/get/
clear lifecycle, validation errors, ephemeral forks, and the goals feature
gate). This is a protocol audit because the TypeScript SDK does not expose the
app-server goal methods:

```powershell
npm --prefix sdktests run test:raw:goal -- --rust <rust-codex> --go <go-codex.exe>
```

Scenarios may override environment variables for their own run (`env` in
`src/scenarios.ts`). Values stay in the scenario definition as fixtures, the
worker merges them over the inherited environment, and `run-manifest.json`
records the variable *names* only (`scenario.envNames`), never the values. A
scenario that sets `env` must stay opt-in until it has been verified live; the
current consumer is `auth-invalid-key`, which overrides `OPENAI_API_KEY` with a
fixture value and asserts that a rejected credential ends the turn as a
comparable authentication failure instead of a crash or hang. It is opt-in
because it only fires when the shared `CODEX_HOME` authenticates through that
provider.

Run the full rolled-fork/ephemeral-side lifecycle audit and the bidirectional
Rust/Go persisted-session compatibility audit:

```powershell
npm --prefix sdktests run test:raw:rolled-fork -- --rust <rust-codex> --go <go-codex.exe> --sdk D:\qax\reagent\dev\git\codex\sdk\typescript
npm --prefix sdktests run test:raw:session-compat -- --rust <rust-codex> --go <go-codex.exe> --sdk D:\qax\reagent\dev\git\codex\sdk\typescript
```

Audit managed feature requirements directly through the raw app-server
protocol. This remains outside the SDK parity matrix because the TypeScript SDK
does not expose `configRequirements/read`:

```powershell
npm --prefix sdktests run test:raw:requirements -- --rust <rust-codex> --rust-app-server <rust-codex-app-server> --go <go-codex.exe>
```

The Rust app-server must be a debug build because the upstream managed-config
fixture hook is intentionally compiled out of release builds.

Run one expanded scenario or the approved matrix:

```powershell
npm --prefix sdktests run test:parity -- --scenario workspace-structured-read --rust <rust-codex> --go <go-codex.exe> --sdk D:\qax\reagent\dev\git\codex\sdk\typescript
npm --prefix sdktests run test:parity -- --all --rust <rust-codex> --go <go-codex.exe> --sdk D:\qax\reagent\dev\git\codex\sdk\typescript
```

Start an approved matrix at a named scenario, or resume an interrupted suite:

```powershell
npm --prefix sdktests run test:parity -- --all --from persistent-resume --rust <rust-codex> --go <go-codex.exe> --sdk D:\qax\reagent\dev\git\codex\sdk\typescript
npm --prefix sdktests run test:parity -- --resume <suite-directory> --rust <rust-codex> --go <go-codex.exe> --sdk D:\qax\reagent\dev\git\codex\sdk\typescript
```

Each matrix writes `suite-summary.json`. Resume verifies the platform and the
Rust, Go, and SDK hashes, marks a previously running scenario incomplete, and
skips scenarios already completed. Each scenario artifact also has a
`run-state.json` with its running, completed, or incomplete state.

Transient provider and worker failures can be retried per scenario without
hiding their evidence:

```powershell
npm --prefix sdktests run test:parity -- --all --infra-retries 3 --fail-fast-infra --rust <rust-codex> --go <go-codex.exe> --sdk D:\qax\reagent\dev\git\codex\sdk\typescript
```

The default is zero retries. Only `infra_failure` results are retried;
behavior mismatches are final. Every attempt and artifact is retained in the
suite summary, with a 15/30/60-second capped exponential delay between retries.
With `--fail-fast-infra`, exhausting those retries stops the suite immediately
and leaves its remaining scenarios pending instead of spending more live calls.

Only one live runner can own the repository-wide lock. A second runner exits
without disturbing the active process. Use `--recover-lock` only when the
recorded owner is known to be stuck; recovery terminates that recorded process
tree before acquiring the lock. Unreadable lock ownership is never removed
automatically.

Use `--order go-rust` to alternate which implementation runs first during repeated sampling.

For reproducible targeted reruns, pin the same model settings for both
implementations without changing the host `config.toml`:

```powershell
npm --prefix sdktests run test:parity -- --scenario persistent-resume --model <account-supported-model> --reasoning-effort high --rust <rust-codex> --go <go-codex.exe> --sdk D:\qax\reagent\dev\git\codex\sdk\typescript
```

Pinned model settings are recorded in artifacts and suite identity, so a suite
cannot be resumed with different values.

The approved matrix covers single-turn streaming, schema-constrained workspace
reading through the shell, and persisted thread resume across CLI processes.

Scenarios marked `optIn` are excluded from `--all`. Run them explicitly with
`--scenario`; they may require interactive approval or elevated Windows sandbox
setup that is unsuitable for an unattended matrix.

The nine required scenario classes - single turn, streaming events, multi-turn
resume, workspace read, file write, command execution, config mapping, input
types, and interrupt/error paths - are pinned in
`src/required_classes_test.ts`. That test fails if a named scenario is renamed or
removed, and fails if a class loses its last scenario that `--all` reaches, so
the matrix cannot quietly shrink below the classes it claims to cover. A class
that only opt-in scenarios can cover has to declare `optInOnlyReason`.

Scenarios that race two writers against one persisted thread (for example
`resume-concurrent-nonoverlap`) declare `expected.workspaceAlternatives`. Each
group names paths that only one concurrent writer may create, so the comparator
requires exactly one member to change on each side and keeps that group out of the
cross-implementation diff: which member wins the writer lock is scheduling noise in
both implementations, while a run in which both writers applied their branch still
fails the contract.

The Windows-only screen capture scenario exercises the complete live path from
desktop capture through `view_image` inspection to a structured description:

```powershell
npm --prefix sdktests run test:parity -- --scenario windows-screen-capture-description --rust <rust-codex> --go <go-codex.exe> --sdk D:\qax\reagent\dev\git\codex\sdk\typescript
```

MCP function-listing scenarios drive the same Chinese prompts through the
configured ida/angr MCP servers against the `../test/bwrap` ELF fixture
(copied into each isolated implementation directory so `../test/bwrap`
resolves from the fixture workspace). The three scenarios are
`mcp-list-funcs-generic`, `mcp-list-funcs-ida`, and `mcp-list-funcs-angr`.
They require the local MCP servers to be reachable; the runner pre-flights
the `[mcp_servers.*]` URLs from the user config before spending model calls
and fails fast as an infrastructure failure when a server is down.

The prebuilt ELF fixture is resolved from `<repo>/../test/bwrap` and then
`<repo>/../bwrap`; set `SDKTESTS_BWRAP_FIXTURE` to point at a copy elsewhere.
A scenario whose fixture or MCP configuration is missing is recorded as an
incomplete scenario with that reason, and the rest of the matrix keeps running
instead of aborting the suite.

```powershell
npm --prefix sdktests run test:parity -- --scenario mcp-list-funcs-ida --rust <rust-codex> --go <go-codex.exe> --sdk D:\qax\reagent\dev\git\codex\sdk\typescript
npm --prefix sdktests run test:parity -- --scenario mcp-list-funcs-angr --rust <rust-codex> --go <go-codex.exe> --sdk D:\qax\reagent\dev\git\codex\sdk\typescript
```

The CLI exits with `0` for parity, `1` for a behavior mismatch, and `2` for an
infrastructure failure. `report --all --require-pinned-baseline` adds `3` for
unpinned evidence, ranked below the other two.

The live runner intentionally does not pass an explicit model or reasoning
effort to the SDK. It uses the current Codex config copied into isolated
`CODEX_HOME` directories for each implementation.

Unit tests need no model, network access or child process:

```powershell
npm --prefix sdktests run test:unit
npm --prefix sdktests run test:unit:inproc
```

`test:unit` runs every `src/*_test.ts` in file isolation, which needs permission
to spawn a child process per file. `test:unit:inproc` runs the same files with
`--test-isolation=none` for environments that deny process creation; add new
test files to that script when you add them.
