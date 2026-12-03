import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import {
  collectMatrixInputs,
  contractDiff,
  matrixExitCode,
  runMatrixReport,
  scanArtifacts,
  sdkDistHash,
  selectMatrixEntries,
  summarizeCoverage,
} from "./matrix.ts";
import { runCLI } from "./cli.ts";
import { scenarios } from "./scenarios.ts";

function event(type: string, item?: Record<string, unknown>) {
  return item ? { type, item } : { type };
}

function recording(events: any[], extra: Record<string, unknown> = {}) {
  return {
    status: "ok",
    events,
    turns: [{ index: 0, events }],
    workspace: { before: {}, after: {} },
    ...extra,
  };
}

function passingEvents(text = "DONE") {
  return [
    event("thread.started"),
    event("turn.started"),
    event("item.started", { id: "cmd-1", type: "command_execution", command: "Write-Output OK", status: "in_progress" }),
    event("item.completed", { id: "cmd-1", type: "command_execution", command: "Write-Output OK", status: "completed", exit_code: 0, aggregated_output: "OK" }),
    event("item.completed", { id: "msg-1", type: "agent_message", text }),
    event("turn.completed"),
  ];
}

function writeArtifact(
  artifactsRoot: string,
  directoryName: string,
  options: {
    rust?: any;
    go?: any;
    scenario?: string | null;
    withBinaries?: boolean;
    sdkPath?: string | null;
    sdkDistHash?: string | null;
    parityRustBaseline?: string | null;
    rustBinarySha256?: string | null;
    rustBinaryVersion?: string | null;
    rustBaselineDrift?: boolean;
    mismatchClassification?: "go-bug" | "sdk-assumption" | "platform-difference";
    expectedBlock?: Record<string, unknown>;
    scenarioTimeoutMs?: number;
  } = {},
) {
  const artifactDir = path.join(artifactsRoot, directoryName);
  mkdirSync(path.join(artifactDir, "raw"), { recursive: true });
  writeFileSync(path.join(artifactDir, "raw", "rust.json"), JSON.stringify(options.rust ?? recording(passingEvents())));
  writeFileSync(path.join(artifactDir, "raw", "go.json"), JSON.stringify(options.go ?? recording(passingEvents())));
  writeFileSync(path.join(artifactDir, "run-manifest.json"), JSON.stringify({
    scenario: {
      name: options.scenario === null ? undefined : options.scenario ?? "alpha",
      ...(typeof options.scenarioTimeoutMs === "number"
        ? { timeoutMs: options.scenarioTimeoutMs }
        : {}),
      expected: options.expectedBlock ?? {
        expectedTurns: 1,
        requireUsage: false,
        workspaceMutation: "none",
        eventSequenceComparison: "semantic-tools",
        agentMessageComparison: "final-per-turn",
        requireStartedCompletedPairs: ["command_execution"],
        requireSingleFinalAgentMessagePerTurn: true,
        forbidEmptyCommandExecutions: true,
        ...(options.mismatchClassification
          ? { mismatchClassification: options.mismatchClassification }
          : {}),
      },
    },
    ...(options.withBinaries === false ? {} : {
      baseline: {
        parityRustBaseline: options.parityRustBaseline ?? "abc123",
        rustBaselineDrift: options.rustBaselineDrift ?? false,
      },
      binaries: {
        rust: {
          path: "C:\\rust\\codex.exe",
          version: options.rustBinaryVersion ?? "codex-cli 0.0.0",
          sha256: options.rustBinarySha256 ?? "pinned-binary",
        },
        go: { path: "D:\\go\\codex-go.exe" },
      },
      sdk: {
        path: options.sdkPath ?? "D:\\codex\\sdk\\typescript",
        distHash: options.sdkDistHash ?? "current-dist",
      },
    }),
  }));
  return artifactDir;
}

function withTempRoot(t: any): string {
  const root = mkdtempSync(path.join(os.tmpdir(), "sdktests-matrix-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  return root;
}

test("scanArtifacts keeps paired recordings and skips protocol audits", (t) => {
  const root = withTempRoot(t);
  writeArtifact(root, "2026-11-30T010000000Z-alpha", { scenario: "alpha" });
  writeArtifact(root, "2026-12-02T030000001Z-beta", { scenario: null });
  const auditDir = path.join(root, "2026-12-02T040000000Z-raw_goal");
  mkdirSync(path.join(auditDir, "raw"), { recursive: true });
  writeFileSync(path.join(auditDir, "raw", "rust.json"), "{}");
  writeFileSync(path.join(auditDir, "raw", "go.json"), "{}");
  writeFileSync(path.join(auditDir, "run-manifest.json"), JSON.stringify({
    driver: "raw-app-server-jsonrpc",
    scenario: "raw_goal",
  }));
  mkdirSync(path.join(root, "2026-12-02T050000000Z-half-written", "raw"), { recursive: true });
  writeFileSync(path.join(root, "2026-12-02T050000000Z-half-written", "raw", "rust.json"), "{}");
  const contractlessDir = path.join(root, "2026-12-02T060000000Z-no-contract");
  mkdirSync(path.join(contractlessDir, "raw"), { recursive: true });
  writeFileSync(path.join(contractlessDir, "raw", "rust.json"), JSON.stringify(recording(passingEvents())));
  writeFileSync(path.join(contractlessDir, "raw", "go.json"), JSON.stringify(recording(passingEvents())));
  writeFileSync(path.join(contractlessDir, "run-manifest.json"), JSON.stringify({
    scenario: { name: "no-contract" },
  }));
  mkdirSync(path.join(root, "suites"), { recursive: true });

  const scan = scanArtifacts(root);
  assert.deepEqual(scan.entries.map((entry) => entry.scenario), ["alpha", "beta"]);
  assert.deepEqual(scan.entries.map((entry) => entry.stamp), [
    "2026-11-30T010000000Z",
    "2026-12-02T030000001Z",
  ]);
  assert.deepEqual(scan.skipped, [
    { artifact: "2026-12-02T040000000Z-raw_goal", reason: "protocol-audit" },
    { artifact: "2026-12-02T050000000Z-half-written", reason: "unpaired" },
    { artifact: "2026-12-02T060000000Z-no-contract", reason: "missing-contract" },
  ]);
});

test("selectMatrixEntries keeps the newest artifact per scenario unless every artifact is requested", (t) => {
  const root = withTempRoot(t);
  writeArtifact(root, "2026-11-29T010000000Z-alpha", { scenario: "alpha" });
  writeArtifact(root, "2026-12-01T010000000Z-alpha", { scenario: "alpha" });
  writeArtifact(root, "2026-12-02T010000000Z-beta", { scenario: "beta" });
  const { entries } = scanArtifacts(root);

  assert.deepEqual(
    selectMatrixEntries(entries, { latestPerScenario: true }).map((entry) => entry.stamp),
    ["2026-12-01T010000000Z", "2026-12-02T010000000Z"],
  );
  assert.equal(selectMatrixEntries(entries, { latestPerScenario: false }).length, 3);
  assert.deepEqual(
    selectMatrixEntries(entries, { latestPerScenario: true, scenario: "alpha" })
      .map((entry) => entry.stamp),
    ["2026-12-01T010000000Z"],
  );
});

test("runMatrixReport re-compares saved recordings and writes replay commands", (t) => {
  const root = withTempRoot(t);
  writeArtifact(root, "2026-11-29T010000000Z-alpha", { scenario: "alpha" });
  const goWithoutFinalMessage = recording(
    passingEvents().filter((item) => item.item?.type !== "agent_message"),
  );
  writeArtifact(root, "2026-12-01T010000000Z-alpha", { scenario: "alpha", go: goWithoutFinalMessage });
  writeArtifact(root, "2026-12-02T010000000Z-beta", { scenario: "beta" });

  const latest = runMatrixReport({ artifactsRoot: root, latestPerScenario: true });
  assert.equal(latest.report.totals.artifacts, 2);
  assert.equal(latest.report.totals.pass, 1);
  assert.equal(latest.report.totals.behaviorMismatch, 1);
  assert.equal(matrixExitCode(latest.report), 1);
  assert.deepEqual(latest.report.rows.map((row) => row.superseded), [false, false]);
  const alpha = latest.report.rows.find((row) => row.scenario === "alpha")!;
  assert.equal(alpha.classification, "go-bug");
  assert.match(alpha.firstMismatch ?? "", /agent message/);
  assert.equal(
    alpha.reproCommand,
    'npm --prefix sdktests run test:parity -- --scenario alpha ' +
      '--rust "C:\\rust\\codex.exe" --go "D:\\go\\codex-go.exe" --sdk "D:\\codex\\sdk\\typescript"',
  );
  const markdown = readFileSync(latest.markdownPath, "utf8");
  assert.match(markdown, /npm --prefix sdktests run test:parity -- --scenario alpha/);
  assert.match(markdown, /behavior_mismatch/);
  const saved = JSON.parse(readFileSync(latest.jsonPath, "utf8"));
  assert.equal(saved.totals.behaviorMismatch, 1);
  assert.equal(saved.coverage.defined, scenarios.length);
  assert.ok(saved.coverage.approvedRecorded.includes("alpha") === false);
  assert.ok(markdown.includes("Scenario coverage:"));

  const every = runMatrixReport({ artifactsRoot: root, latestPerScenario: false });
  assert.equal(every.report.totals.artifacts, 3);
  assert.deepEqual(
    every.report.rows.filter((row) => row.scenario === "alpha").map((row) => row.superseded),
    [true, false],
  );
});

test("runMatrixReport fails loudly when no paired recordings are saved", (t) => {
  const root = withTempRoot(t);
  mkdirSync(path.join(root, "2026-12-02T040000000Z-raw_goal_audit"), { recursive: true });
  assert.throws(
    () => runMatrixReport({ artifactsRoot: root, latestPerScenario: true }),
    /No saved Rust\/Go sdktests artifacts/,
  );
  assert.deepEqual(scanArtifacts(root).skipped, [
    { artifact: "2026-12-02T040000000Z-raw_goal_audit", reason: "unpaired" },
  ]);
  assert.throws(
    () => runMatrixReport({ artifactsRoot: root, latestPerScenario: true, scenario: "alpha" }),
    /No saved Rust\/Go sdktests artifacts for scenario alpha/,
  );
});

test("summarizeCoverage separates approved scenarios from opt-in ones", () => {
  const optIn = scenarios.find((scenario) => scenario.optIn)!;
  const approved = scenarios.find((scenario) => !scenario.optIn)!;
  const coverage = summarizeCoverage([approved.name, optIn.name, "not-a-scenario"]);

  assert.equal(coverage.defined, scenarios.length);
  assert.equal(coverage.approved + coverage.optIn, coverage.defined);
  assert.deepEqual(coverage.approvedRecorded, [approved.name]);
  assert.deepEqual(coverage.recordedOptIn, [optIn.name]);
  assert.equal(coverage.approvedRecorded.length + coverage.missing.length, coverage.approved);
  assert.equal(coverage.recordedOptIn.length + coverage.missingOptIn.length, coverage.optIn);
  assert.equal(coverage.missing.includes(approved.name), false);
  assert.equal(coverage.missing.includes(optIn.name), false);
  assert.equal(coverage.recorded.includes("not-a-scenario"), false);
});

test("runMatrixReport keeps a mismatch without a replay command when binary paths are absent", (t) => {
  const root = withTempRoot(t);
  writeArtifact(root, "2026-12-02T010000000Z-beta", {
    scenario: "beta",
    withBinaries: false,
    go: recording(passingEvents().filter((item) => item.item?.type !== "agent_message")),
  });
  const result = runMatrixReport({ artifactsRoot: root, latestPerScenario: true });
  assert.equal(result.report.rows[0].status, "behavior_mismatch");
  assert.equal(result.report.rows[0].reproCommand, null);
  const markdown = readFileSync(result.markdownPath, "utf8");
  assert.match(markdown, /run-manifest\.json is missing binary paths/);
});

function writeParity(
  root: string,
  rustBaseline: string,
  rustBinarySha256: string,
  rustBinaryVersion?: string,
): string {
  const parityPath = path.join(root, "parity.json");
  writeFileSync(parityPath, JSON.stringify({
    rustBaseline,
    rustE2EBinary: {
      sha256: rustBinarySha256,
      ...(rustBinaryVersion ? { version: rustBinaryVersion } : {}),
    },
  }));
  return parityPath;
}

function writeSdk(root: string, contents: string): string {
  const sdkDir = path.join(root, "sdk", "typescript");
  mkdirSync(path.join(sdkDir, "dist"), { recursive: true });
  writeFileSync(path.join(sdkDir, "dist", "index.js"), contents);
  return sdkDir;
}

test("runMatrixReport flags recordings made with different inputs", (t) => {
  const root = withTempRoot(t);
  const artifactsRoot = path.join(root, "artifacts");
  const sdkDir = writeSdk(root, "export const version = 1;\n");
  const currentHash = sdkDistHash(sdkDir)!;
  const parityPath = writeParity(root, "abc123", "pinned-binary");
  writeArtifact(artifactsRoot, "2026-12-02T010000000Z-alpha", {
    scenario: "alpha",
    sdkPath: sdkDir,
    sdkDistHash: "old-dist",
    parityRustBaseline: "older-base",
    rustBinarySha256: "other-binary",
  });
  writeArtifact(artifactsRoot, "2026-12-02T020000000Z-beta", {
    scenario: "beta",
    sdkPath: sdkDir,
    sdkDistHash: currentHash,
    parityRustBaseline: "abc123",
    rustBinarySha256: "pinned-binary",
  });

  const result = runMatrixReport({
    artifactsRoot,
    latestPerScenario: true,
    parityPath,
    sdkPath: sdkDir,
  });
  assert.equal(result.report.inputs.rustBaseline, "abc123");
  assert.equal(result.report.inputs.sdkDistHash, currentHash);
  assert.equal(result.report.totals.sdkDistStale, 1);
  assert.equal(result.report.totals.rustBaselineStale, 1);
  assert.equal(result.report.totals.rustBinaryMismatch, 1);
  assert.equal(result.report.totals.evidenceUnknown, 0);
  const alpha = result.report.rows.find((row) => row.scenario === "alpha")!;
  const beta = result.report.rows.find((row) => row.scenario === "beta")!;
  assert.equal(alpha.evidence.sdkDistStale, true);
  assert.equal(alpha.evidence.rustBaselineStale, true);
  assert.equal(alpha.evidence.rustBinaryMatchesPinned, false);
  assert.equal(beta.evidence.sdkDistStale, false);
  assert.equal(beta.evidence.rustBinaryMatchesPinned, true);
  const markdown = readFileSync(result.markdownPath, "utf8");
  assert.match(markdown, /## Recorded against different inputs/);
  assert.match(markdown, /- alpha: SDK dist old-dist, parity baseline older-base/);
  assert.match(markdown, /1 row recorded with a different SDK dist/);
});

test("collectMatrixInputs derives the SDK path from the newest recording", (t) => {
  const root = withTempRoot(t);
  const artifactsRoot = path.join(root, "artifacts");
  const sdkDir = writeSdk(root, "export const version = 2;\n");
  const parityPath = writeParity(root, "abc123", "pinned-binary");
  writeArtifact(artifactsRoot, "2026-12-01T010000000Z-alpha", { scenario: "alpha" });
  writeArtifact(artifactsRoot, "2026-12-02T010000000Z-alpha", {
    scenario: "alpha",
    sdkPath: sdkDir,
  });
  const { entries } = scanArtifacts(artifactsRoot);

  const derived = collectMatrixInputs({ parityPath, artifacts: entries });
  assert.equal(derived.sdkPath, sdkDir);
  assert.equal(derived.sdkDistHash, sdkDistHash(sdkDir));
  assert.equal(derived.expectedRustBinarySha256, "pinned-binary");

  const none = collectMatrixInputs({ parityPath, artifacts: [] });
  assert.equal(none.sdkPath, null);
  assert.equal(none.sdkDistHash, null);
});

test("report refuses to re-compare a raw protocol audit", async (t) => {
  const root = withTempRoot(t);
  const auditDir = path.join(root, "2026-12-02T040000000Z-raw_goal");
  mkdirSync(path.join(auditDir, "raw"), { recursive: true });
  writeFileSync(path.join(auditDir, "raw", "rust.json"), "{}");
  writeFileSync(path.join(auditDir, "raw", "go.json"), "{}");
  writeFileSync(path.join(auditDir, "run-manifest.json"), JSON.stringify({
    driver: "raw-app-server-jsonrpc",
    scenario: "raw_goal",
  }));

  await assert.rejects(
    runCLI({
      args: ["report", "--artifact", auditDir],
      signal: new AbortController().signal,
      log: () => {},
    }),
    /is a raw app-server protocol audit/,
  );
});

test("report warns when a saved artifact has no scenario contract", async (t) => {
  const root = withTempRoot(t);
  const artifactDir = path.join(root, "2026-12-02T040000000Z-no-contract");
  mkdirSync(path.join(artifactDir, "raw"), { recursive: true });
  writeFileSync(path.join(artifactDir, "raw", "rust.json"), JSON.stringify(recording(passingEvents())));
  writeFileSync(path.join(artifactDir, "raw", "go.json"), JSON.stringify(recording(passingEvents())));
  writeFileSync(path.join(artifactDir, "run-manifest.json"), JSON.stringify({
    scenario: { name: "no-contract" },
  }));
  const lines: string[] = [];

  const code = await runCLI({
    args: ["report", "--artifact", artifactDir],
    signal: new AbortController().signal,
    log: (message: string) => lines.push(message),
  });
  assert.equal(typeof code, "number");
  assert.ok(
    lines.some((line) => /has no scenario\.expected contract/.test(line)),
    `expected a contract warning, saw: ${lines.join(" | ")}`,
  );
});

test("runMatrixReport marks hint-labelled classifications", (t) => {
  const root = withTempRoot(t);
  const artifactsRoot = path.join(root, "artifacts");
  const parityPath = writeParity(root, "abc123", "pinned-binary");
  writeArtifact(artifactsRoot, "2026-12-02T010000000Z-alpha", {
    scenario: "alpha",
    go: recording(passingEvents().filter((item) => item.item?.type !== "agent_message")),
    mismatchClassification: "go-bug",
  });
  const result = runMatrixReport({ artifactsRoot, latestPerScenario: true, parityPath });

  assert.equal(result.report.rows[0].classificationSource, "hint");
  assert.equal(result.report.totals.hintedClassifications, 1);
  const markdown = readFileSync(result.markdownPath, "utf8");
  assert.match(markdown, /\| alpha \| behavior_mismatch \| go-bug \(hint\) \|/);
  assert.match(markdown, /## Labels declared by scenario hints/);
});

test("contractDiff compares expected blocks key by key regardless of order", () => {
  assert.deepEqual(contractDiff({ a: 1, b: [1, 2] }, { b: [1, 2], a: 1 }), []);
  assert.deepEqual(
    contractDiff({ a: 1, b: 2 }, { a: 1, b: 3, c: 4 }),
    ["b", "c"],
  );
  assert.deepEqual(contractDiff({}, { workspaceAlternatives: [{ paths: ["x"] }] }), [
    "workspaceAlternatives",
  ]);
});

test("runMatrixReport flags a recording made under an earlier scenario contract", (t) => {
  const root = withTempRoot(t);
  const artifactsRoot = path.join(root, "artifacts");
  const parityPath = writeParity(root, "abc123", "pinned-binary");
  const name = "streaming-smoke";
  const declared = scenarios.find((scenario) => scenario.name === name)!.expected;
  writeArtifact(artifactsRoot, "2026-12-02T010000000Z-current", {
    scenario: name,
    expectedBlock: JSON.parse(JSON.stringify(declared)),
  });
  writeArtifact(artifactsRoot, "2026-12-01T010000000Z-older", {
    scenario: name,
    expectedBlock: { ...JSON.parse(JSON.stringify(declared)), minAgentMessages: 99 },
  });
  writeArtifact(artifactsRoot, "2026-12-02T020000000Z-unknown", {
    scenario: "not-a-declared-scenario",
  });

  const result = runMatrixReport({ artifactsRoot, latestPerScenario: false, parityPath });
  const byScenario = new Map(result.report.rows.map((row) => [row.scenario + row.stamp, row]));
  const current = byScenario.get(`${name}2026-12-02T010000000Z`)!;
  const older = byScenario.get(`${name}2026-12-01T010000000Z`)!;
  const unknown = byScenario.get("not-a-declared-scenario2026-12-02T020000000Z")!;
  assert.equal(current.contractStale, false);
  assert.deepEqual(current.contractDiffs, []);
  assert.equal(older.contractStale, true);
  assert.deepEqual(older.contractDiffs, ["minAgentMessages"]);
  assert.equal(unknown.contractStale, null);
  assert.equal(result.report.totals.contractStale, 1);
  assert.equal(result.report.totals.contractUnknown, 1);
  const markdown = readFileSync(result.markdownPath, "utf8");
  assert.match(markdown, /## Recorded under an earlier scenario contract/);
  assert.match(markdown, /differs in minAgentMessages/);
});

test("matrixExitCode ranks behaviour mismatches over infrastructure failures", () => {
  const base = {
    version: 1 as const,
    generatedAt: "2026-12-02T00:00:00.000Z",
    artifactsRoot: "artifacts",
    latestPerScenario: true,
    scenarioFilter: null,
    skipped: [],
    rows: [],
  };
  const totals = (pass: number, behaviorMismatch: number, infraFailure: number) => ({
    ...base,
    totals: { artifacts: pass + behaviorMismatch + infraFailure, pass, behaviorMismatch, infraFailure, scenarios: 1 },
  });
  assert.equal(matrixExitCode(totals(3, 0, 0)), 0);
  assert.equal(matrixExitCode(totals(2, 0, 1)), 2);
  assert.equal(matrixExitCode(totals(1, 1, 1)), 1);
});

test("runMatrixReport names the Rust binary that produced unpinned evidence", (t) => {
  const root = withTempRoot(t);
  const artifactsRoot = path.join(root, "artifacts");
  const sdkDir = writeSdk(root, "export const version = 9;\n");
  const currentHash = sdkDistHash(sdkDir)!;
  const parityPath = writeParity(root, "abc123", "pinned-binary", "codex-cli 0.0.0");
  const base = {
    sdkPath: sdkDir,
    sdkDistHash: currentHash,
    parityRustBaseline: "abc123",
  };
  // Two rebuilds of the pinned version and one recording of a released binary.
  writeArtifact(artifactsRoot, "2026-12-02T010000000Z-alpha", {
    ...base,
    scenario: "alpha",
    rustBinarySha256: "rebuild-binary",
    rustBinaryVersion: "codex-cli 0.0.0",
  });
  writeArtifact(artifactsRoot, "2026-12-02T010000001Z-gamma", {
    ...base,
    scenario: "gamma",
    rustBinarySha256: "rebuild-binary",
    rustBinaryVersion: "codex-cli 0.0.0",
  });
  writeArtifact(artifactsRoot, "2026-12-02T010000002Z-delta", {
    ...base,
    scenario: "delta",
    rustBinarySha256: "release-binary",
    rustBinaryVersion: "codex-cli 0.172.0",
  });
  writeArtifact(artifactsRoot, "2026-12-02T020000000Z-beta", {
    ...base,
    scenario: "beta",
    rustBinarySha256: "pinned-binary",
  });

  const result = runMatrixReport({
    artifactsRoot,
    latestPerScenario: true,
    parityPath,
    sdkPath: sdkDir,
  });
  assert.equal(result.report.totals.rustBinaryMismatch, 3);
  assert.equal(result.report.inputs.expectedRustBinaryVersion, "codex-cli 0.0.0");
  assert.deepEqual(result.report.unpinnedRustBinaries, [
    {
      version: "codex-cli 0.0.0",
      path: "C:\\rust\\codex.exe",
      rows: 2,
      pinnedVersion: true,
    },
    {
      version: "codex-cli 0.172.0",
      path: "C:\\rust\\codex.exe",
      rows: 1,
      pinnedVersion: false,
    },
  ]);
  const alpha = result.report.rows.find((row) => row.scenario === "alpha")!;
  assert.equal(alpha.evidence.recordedRustBinaryVersion, "codex-cli 0.0.0");
  assert.equal(alpha.evidence.recordedRustBinaryPath, "C:\\rust\\codex.exe");
  const markdown = readFileSync(result.markdownPath, "utf8");
  assert.match(markdown, /## Recordings not produced by the pinned Rust binary/);
  assert.match(markdown, /codex-cli 0\.0\.0 at .*: 2 rows \(a rebuild of the pinned version/);
  assert.match(markdown, /codex-cli 0\.172\.0 at .*: 1 row \(a different baseline version\)/);
  assert.match(
    markdown,
    /Unpinned Rust binaries: codex-cli 0\.0\.0 \(2 rows, rebuild\), codex-cli 0\.172\.0 \(1 row, other baseline\)/,
  );
});

test("matrixExitCode gates unpinned evidence only when asked", (t) => {
  const root = withTempRoot(t);
  const artifactsRoot = path.join(root, "artifacts");
  const sdkDir = writeSdk(root, "export const version = 10;\n");
  const currentHash = sdkDistHash(sdkDir)!;
  const parityPath = writeParity(root, "abc123", "pinned-binary");
  writeArtifact(artifactsRoot, "2026-12-02T010000000Z-alpha", {
    scenario: "alpha",
    sdkPath: sdkDir,
    sdkDistHash: currentHash,
    parityRustBaseline: "abc123",
    rustBinarySha256: "release-binary",
  });
  const result = runMatrixReport({
    artifactsRoot,
    latestPerScenario: true,
    parityPath,
    sdkPath: sdkDir,
  });
  assert.equal(result.report.totals.pass, 1);
  assert.equal(matrixExitCode(result.report), 0);
  assert.equal(matrixExitCode(result.report, { requirePinnedBaseline: true }), 3);
});

test("report --all --require-pinned-baseline fails unpinned evidence", async (t) => {
  const root = withTempRoot(t);
  const artifactsRoot = path.join(root, "artifacts");
  const sdkDir = writeSdk(root, "export const version = 11;\n");
  const currentHash = sdkDistHash(sdkDir)!;
  writeArtifact(artifactsRoot, "2026-12-02T010000000Z-streaming-smoke", {
    scenario: "streaming-smoke",
    sdkPath: sdkDir,
    sdkDistHash: currentHash,
    parityRustBaseline: "abc123",
    rustBinarySha256: "release-binary",
    rustBinaryVersion: "codex-cli 0.172.0",
  });
  const lines: string[] = [];
  const gated = await runCLI({
    args: ["report", "--all", "--require-pinned-baseline"],
    signal: new AbortController().signal,
    artifactsRoot,
    log: (message: string) => lines.push(message),
  });
  assert.equal(gated, 3);
  assert.ok(
    lines.some((line) => /not the pinned one: codex-cli 0\.172\.0/.test(line)),
    `expected an unpinned-binary warning, saw: ${lines.join(" | ")}`,
  );
  const ungated = await runCLI({
    args: ["report", "--all"],
    signal: new AbortController().signal,
    artifactsRoot,
    log: () => {},
  });
  assert.equal(ungated, 0);
});

test("runMatrixReport treats the timeout budget as part of the contract", (t) => {
  const root = withTempRoot(t);
  const artifactsRoot = path.join(root, "artifacts");
  const parityPath = writeParity(root, "abc123", "pinned-binary");
  const name = "streaming-smoke";
  const declared = scenarios.find((scenario) => scenario.name === name)!;
  const expectedBlock = JSON.parse(JSON.stringify(declared.expected));
  writeArtifact(artifactsRoot, "2026-12-02T010000000Z-shorter", {
    scenario: name,
    expectedBlock,
    scenarioTimeoutMs: 60000,
  });
  writeArtifact(artifactsRoot, "2026-12-02T020000000Z-matching", {
    scenario: name,
    expectedBlock,
    scenarioTimeoutMs: declared.timeoutMs,
  });
  writeArtifact(artifactsRoot, "2026-12-02T030000000Z-legacy", {
    scenario: name,
    expectedBlock,
  });

  const result = runMatrixReport({ artifactsRoot, latestPerScenario: false, parityPath });
  const byStamp = new Map(result.report.rows.map((row) => [row.stamp, row]));
  const shorter = byStamp.get("2026-12-02T010000000Z")!;
  const matching = byStamp.get("2026-12-02T020000000Z")!;
  const legacy = byStamp.get("2026-12-02T030000000Z")!;
  assert.equal(shorter.contractStale, true);
  assert.deepEqual(shorter.contractDiffs, ["timeoutMs"]);
  assert.equal(matching.contractStale, false);
  assert.equal(legacy.contractStale, false);
  assert.match(readFileSync(result.markdownPath, "utf8"), /differs in timeoutMs/);
});

test("the markdown summary collapses a huge check detail", (t) => {
  const root = withTempRoot(t);
  const artifactsRoot = path.join(root, "artifacts");
  const parityPath = writeParity(root, "abc123", "pinned-binary");
  const noise = JSON.stringify({
    event: "sampling.start",
    request_body: { input: [{ type: "message", role: "user" }] },
  }).repeat(400);
  const longMessage = `Codex Exec exited with code 1: ${noise}`;
  writeArtifact(artifactsRoot, "2026-12-02T010000000Z-streaming-smoke", {
    scenario: "streaming-smoke",
    go: { ...recording(passingEvents()), status: "error", error: { message: longMessage } },
  });

  const result = runMatrixReport({ artifactsRoot, latestPerScenario: true, parityPath });
  const markdown = readFileSync(result.markdownPath, "utf8");
  assert.ok(
    markdown.includes("more characters in matrix.json and the artifact"),
    "expected the detail to be collapsed with a pointer to the full copies",
  );
  assert.ok(markdown.length < 20000, `markdown should stay readable, got ${markdown.length}`);
  assert.ok(
    !markdown.includes(longMessage.slice(0, 2000)),
    "markdown should not embed the whole check detail",
  );
  const recorded = JSON.parse(readFileSync(result.jsonPath, "utf8"));
  const recordedMismatch = String(recorded.rows[0].firstMismatch);
  assert.ok(
    recordedMismatch.startsWith("go: process completed: "),
    "matrix.json keeps the check name that produced the mismatch",
  );
  assert.ok(
    recordedMismatch.length > longMessage.length,
    "matrix.json keeps the whole detail, not a summary",
  );
  assert.ok(
    recordedMismatch.endsWith(noise.slice(-40)),
    "matrix.json keeps the tail of the detail",
  );
});
