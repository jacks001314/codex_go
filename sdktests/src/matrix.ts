import { createHash } from "node:crypto";
import { existsSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { compareArtifact, type CompareResult } from "./compare.ts";
import { scenarios } from "./scenarios.ts";
import { readJson, repoRoot, writeJson } from "./util.ts";

const artifactStampPattern = /^\d{4}-\d{2}-\d{2}T\d{9}Z-/;

export type MatrixEntry = {
  scenario: string;
  artifactDir: string;
  stamp: string;
};

export type SkippedArtifact = {
  artifact: string;
  reason: "protocol-audit" | "unpaired" | "missing-contract";
};

export type ArtifactScan = {
  entries: MatrixEntry[];
  skipped: SkippedArtifact[];
};

export type MatrixRow = MatrixEntry & {
  status: CompareResult["status"];
  classification: CompareResult["classification"];
  classificationSource: CompareResult["classificationSource"];
  firstMismatch: string | null;
  superseded: boolean;
  reproCommand: string | null;
  evidence: RowEvidence;
  // null means the manifest has no recorded contract or the scenario no longer
  // exists, so staleness cannot be judged.
  contractStale: boolean | null;
  contractDiffs: string[];
};

// A saved recording proves parity only for the SDK build, Rust baseline and
// Rust binary that produced it. These flags say whether the evidence still
// matches today's pinned inputs, so a stale pass cannot be read as current.
export type RowEvidence = {
  recordedSdkDistHash: string | null;
  sdkDistStale: boolean;
  recordedRustBaseline: string | null;
  rustBaselineStale: boolean;
  rustBaselineDrift: boolean;
  recordedRustBinarySha256: string | null;
  // A pass proves parity only for the binary that ran, so the version and path
  // are reported next to the hash instead of leaving an unpinned binary as an
  // unlabelled mismatch.
  recordedRustBinaryVersion: string | null;
  recordedRustBinaryPath: string | null;
  rustBinaryMatchesPinned: boolean;
};

export type MatrixInputs = {
  rustBaseline: string | null;
  expectedRustBinarySha256: string | null;
  expectedRustBinaryVersion: string | null;
  sdkDistHash: string | null;
  sdkPath: string | null;
};

export type MatrixReport = {
  version: 1;
  generatedAt: string;
  artifactsRoot: string;
  latestPerScenario: boolean;
  scenarioFilter: string | null;
  totals: {
    artifacts: number;
    pass: number;
    behaviorMismatch: number;
    infraFailure: number;
    scenarios: number;
    sdkDistStale: number;
    rustBaselineStale: number;
    rustBinaryMismatch: number;
    evidenceUnknown: number;
    hintedClassifications: number;
    contractStale: number;
    contractUnknown: number;
  };
  inputs: MatrixInputs;
  // Grouped so a report can name which binary produced unpinned evidence
  // instead of only counting the rows that disagree with the pin.
  unpinnedRustBinaries: UnpinnedRustBinary[];
  skipped: SkippedArtifact[];
  coverage: MatrixCoverage;
  rows: MatrixRow[];
};

// A scenario definition without a saved paired recording has no parity
// evidence: it may never have run, or only one implementation produced a
// recording. Listing it keeps the matrix from implying verified coverage.
export type MatrixCoverage = {
  defined: number;
  approved: number;
  optIn: number;
  recorded: string[];
  approvedRecorded: string[];
  missing: string[];
  recordedOptIn: string[];
  missingOptIn: string[];
};

export type MatrixReportPaths = {
  directory: string;
  jsonPath: string;
  markdownPath: string;
  report: MatrixReport;
};

// Saved artifacts are either paired SDK recordings (raw/rust.json plus
// raw/go.json) or protocol-audit transcripts compared by their own scripts.
// Only the paired recordings can be re-compared without another model call.
export function scanArtifacts(artifactsRoot: string): ArtifactScan {
  if (!existsSync(artifactsRoot)) {
    return { entries: [], skipped: [] };
  }
  const entries: MatrixEntry[] = [];
  const skipped: SkippedArtifact[] = [];
  for (const entry of readdirSync(artifactsRoot, { withFileTypes: true })) {
    if (!entry.isDirectory() || entry.name === "suites" || entry.name === "matrix") continue;
    const artifactDir = path.join(artifactsRoot, entry.name);
    if (isProtocolAudit(artifactDir)) {
      skipped.push({ artifact: entry.name, reason: "protocol-audit" });
      continue;
    }
    if (!existsSync(path.join(artifactDir, "raw", "rust.json")) ||
      !existsSync(path.join(artifactDir, "raw", "go.json"))) {
      skipped.push({ artifact: entry.name, reason: "unpaired" });
      continue;
    }
    if (!hasScenarioContract(artifactDir)) {
      // Comparing without the declared contract would silently fall back to
      // default expectations, which can report a pass the scenario never
      // asserted. Such a recording is not evidence.
      skipped.push({ artifact: entry.name, reason: "missing-contract" });
      continue;
    }
    entries.push({
      scenario: artifactScenario(artifactDir, entry.name),
      artifactDir,
      stamp: artifactStamp(entry.name),
    });
  }
  entries.sort((left, right) => left.stamp.localeCompare(right.stamp) ||
    left.scenario.localeCompare(right.scenario));
  skipped.sort((left, right) => left.artifact.localeCompare(right.artifact));
  return { entries, skipped };
}

// Raw app-server audits drive the JSON-RPC surface directly and compare their
// own normalized transcripts; re-running the SDK comparator over them would
// report an infrastructure failure for a passing protocol audit.
export function isProtocolAudit(artifactDir: string): boolean {
  const manifestPath = path.join(artifactDir, "run-manifest.json");
  if (!existsSync(manifestPath)) return false;
  try {
    const manifest = readJson(manifestPath);
    if (typeof manifest?.driver === "string" && manifest.driver.trim()) return true;
    return manifest?.scenario !== undefined && typeof manifest.scenario !== "object";
  } catch {
    return false;
  }
}

export function hasScenarioContract(artifactDir: string): boolean {
  const manifestPath = path.join(artifactDir, "run-manifest.json");
  if (!existsSync(manifestPath)) return false;
  try {
    const expected = readJson(manifestPath)?.scenario?.expected;
    return Boolean(expected) && typeof expected === "object" && !Array.isArray(expected);
  } catch {
    return false;
  }
}

function artifactStamp(directoryName: string): string {
  const match = artifactStampPattern.exec(directoryName);
  return match ? match[0].slice(0, -1) : directoryName;
}

function artifactScenario(artifactDir: string, directoryName: string): string {
  const manifestPath = path.join(artifactDir, "run-manifest.json");
  if (existsSync(manifestPath)) {
    try {
      const name = readJson(manifestPath)?.scenario?.name;
      if (typeof name === "string" && name.trim()) return name.trim();
    } catch {
      // Fall back to the directory suffix so one unreadable manifest cannot
      // hide the rest of the matrix.
    }
  }
  const match = artifactStampPattern.exec(directoryName);
  return match ? directoryName.slice(match[0].length) : directoryName;
}

export function selectMatrixEntries(
  entries: MatrixEntry[],
  options: { scenario?: string | null; latestPerScenario: boolean },
): MatrixEntry[] {
  const filtered = options.scenario
    ? entries.filter((entry) => entry.scenario === options.scenario)
    : entries;
  if (!options.latestPerScenario) return filtered;
  const latest = new Map<string, MatrixEntry>();
  for (const entry of filtered) {
    const current = latest.get(entry.scenario);
    if (!current || current.stamp.localeCompare(entry.stamp) <= 0) {
      latest.set(entry.scenario, entry);
    }
  }
  return [...latest.values()].sort((left, right) => left.scenario.localeCompare(right.scenario));
}

export function buildMatrixRow(
  entry: MatrixEntry,
  superseded: boolean,
  inputs: MatrixInputs,
): MatrixRow {
  const result = compareArtifact(entry.artifactDir);
  const contract = contractComparison(entry);
  return {
    ...entry,
    status: result.status,
    classification: result.classification,
    classificationSource: result.classificationSource,
    firstMismatch: result.firstMismatch,
    superseded,
    reproCommand: reproCommand(entry),
    evidence: rowEvidence(entry, inputs),
    contractStale: contract.stale,
    contractDiffs: contract.diffs,
  };
}

// A recording only judges the contract that was declared when it ran. When the
// scenario contract changed afterwards, the saved verdict says nothing about the
// current contract, so the matrix reports the difference instead of a green.
function contractComparison(entry: MatrixEntry): { stale: boolean | null; diffs: string[] } {
  const manifestPath = path.join(entry.artifactDir, "run-manifest.json");
  if (!existsSync(manifestPath)) return { stale: null, diffs: [] };
  let manifestScenario: any;
  try {
    manifestScenario = readJson(manifestPath)?.scenario;
  } catch {
    return { stale: null, diffs: [] };
  }
  const recorded = manifestScenario?.expected;
  if (!recorded || typeof recorded !== "object") return { stale: null, diffs: [] };
  const scenario = scenarios.find((candidate) => candidate.name === entry.scenario);
  const current = scenario?.expected;
  if (!current || !scenario) return { stale: null, diffs: [] };
  // The timeout budget is part of the contract: a run recorded under a shorter
  // budget can time out where the declared one would not. Recordings that
  // predate the field are compared on their expected block only, so they are
  // not all reported as drifted at once.
  const left: Record<string, unknown> = { ...recorded };
  const right: Record<string, unknown> = { ...current };
  if (typeof manifestScenario.timeoutMs === "number") {
    left.timeoutMs = manifestScenario.timeoutMs;
    right.timeoutMs = scenario.timeoutMs;
  }
  const diffs = contractDiff(left, right);
  return { stale: diffs.length > 0, diffs };
}

export function contractDiff(recorded: unknown, current: unknown): string[] {
  const left = (recorded ?? {}) as Record<string, unknown>;
  const right = (current ?? {}) as Record<string, unknown>;
  const keys = [...new Set([...Object.keys(left), ...Object.keys(right)])].sort();
  return keys.filter((key) => stableJson(left[key]) !== stableJson(right[key]));
}

export function stableJson(value: unknown): string {
  if (Array.isArray(value)) return `[${value.map(stableJson).join(",")}]`;
  if (value && typeof value === "object") {
    const keys = Object.keys(value as Record<string, unknown>).sort();
    return `{${keys
      .map((key) => `${JSON.stringify(key)}:${stableJson((value as Record<string, unknown>)[key])}`)
      .join(",")}}`;
  }
  return JSON.stringify(value ?? null);
}

// The pinned inputs come from parity.json, except the SDK dist hash, which is
// computed from the SDK tree on disk: that is the build a rerun would use.
export function collectMatrixInputs(options: {
  parityPath?: string;
  sdkPath?: string | null;
  artifacts: MatrixEntry[];
}): MatrixInputs {
  let parity: any = null;
  const parityPath = options.parityPath ?? path.join(repoRoot, "parity.json");
  if (existsSync(parityPath)) {
    try {
      parity = readJson(parityPath);
    } catch {
      parity = null;
    }
  }
  const sdkPath = options.sdkPath ?? newestRecordedSdkPath(options.artifacts);
  return {
    rustBaseline: typeof parity?.rustBaseline === "string" ? parity.rustBaseline : null,
    expectedRustBinarySha256:
      typeof parity?.rustE2EBinary?.sha256 === "string" ? parity.rustE2EBinary.sha256 : null,
    expectedRustBinaryVersion:
      typeof parity?.rustE2EBinary?.version === "string" ? parity.rustE2EBinary.version : null,
    sdkDistHash: sdkDistHash(sdkPath),
    sdkPath: sdkPath && existsSync(path.join(sdkPath, "dist", "index.js")) ? sdkPath : null,
  };
}

export function sdkDistHash(sdkPath: string | null | undefined): string | null {
  if (!sdkPath) return null;
  const index = path.join(sdkPath, "dist", "index.js");
  if (!existsSync(index)) return null;
  return createHash("sha256").update(readFileSync(index)).digest("hex");
}

function newestRecordedSdkPath(entries: MatrixEntry[]): string | null {
  const sorted = [...entries].sort((left, right) => right.stamp.localeCompare(left.stamp));
  for (const entry of sorted) {
    const manifestPath = path.join(entry.artifactDir, "run-manifest.json");
    if (!existsSync(manifestPath)) continue;
    try {
      const recorded = readJson(manifestPath);
      const candidate = binaryPath(recorded?.sdk?.path, recorded?.identity?.sdkPath);
      if (candidate && existsSync(path.join(candidate, "dist", "index.js"))) return candidate;
    } catch {
      // Fall through to the next newest artifact.
    }
  }
  return null;
}

function rowEvidence(entry: MatrixEntry, inputs: MatrixInputs): RowEvidence {
  const manifestPath = path.join(entry.artifactDir, "run-manifest.json");
  let manifest: any = null;
  if (existsSync(manifestPath)) {
    try {
      manifest = readJson(manifestPath);
    } catch {
      manifest = null;
    }
  }
  const recordedSdkDistHash =
    typeof manifest?.sdk?.distHash === "string" ? manifest.sdk.distHash : null;
  const recordedRustBaseline =
    typeof manifest?.baseline?.parityRustBaseline === "string"
      ? manifest.baseline.parityRustBaseline
      : null;
  const recordedRustBinarySha256 =
    typeof manifest?.binaries?.rust?.sha256 === "string" ? manifest.binaries.rust.sha256 : null;
  const recordedRustBinaryVersion =
    typeof manifest?.binaries?.rust?.version === "string" ? manifest.binaries.rust.version : null;
  const recordedRustBinaryPath = binaryPath(
    manifest?.binaries?.rust?.path,
    manifest?.baseline?.rustBinaryPath,
  );
  return {
    recordedSdkDistHash,
    sdkDistStale: Boolean(
      recordedSdkDistHash && inputs.sdkDistHash && recordedSdkDistHash !== inputs.sdkDistHash,
    ),
    recordedRustBaseline,
    rustBaselineStale: Boolean(
      recordedRustBaseline && inputs.rustBaseline && recordedRustBaseline !== inputs.rustBaseline,
    ),
    rustBaselineDrift: manifest?.baseline?.rustBaselineDrift === true,
    recordedRustBinarySha256,
    recordedRustBinaryVersion,
    recordedRustBinaryPath,
    rustBinaryMatchesPinned: Boolean(
      recordedRustBinarySha256 &&
        inputs.expectedRustBinarySha256 &&
        recordedRustBinarySha256 === inputs.expectedRustBinarySha256,
    ),
  };
}

export function reproCommand(entry: MatrixEntry): string | null {
  const manifestPath = path.join(entry.artifactDir, "run-manifest.json");
  if (!existsSync(manifestPath)) return null;
  let manifest: any;
  try {
    manifest = readJson(manifestPath);
  } catch {
    return null;
  }
  const rustPath = binaryPath(manifest?.binaries?.rust?.path, manifest?.baseline?.rustBinaryPath);
  const goPath = binaryPath(manifest?.binaries?.go?.path, manifest?.baseline?.goBinaryPath);
  const sdkPath = binaryPath(manifest?.sdk?.path, manifest?.identity?.sdkPath);
  if (!rustPath || !goPath || !sdkPath) return null;
  return [
    "npm --prefix sdktests run test:parity --",
    `--scenario ${entry.scenario}`,
    `--rust "${rustPath}"`,
    `--go "${goPath}"`,
    `--sdk "${sdkPath}"`,
  ].join(" ");
}

function binaryPath(...candidates: unknown[]): string | null {
  for (const candidate of candidates) {
    if (typeof candidate === "string" && candidate.trim()) return candidate.trim();
  }
  return null;
}

export function summarizeMatrix(input: {
  rows: MatrixRow[];
  artifactsRoot: string;
  latestPerScenario: boolean;
  scenarioFilter: string | null;
  skipped: SkippedArtifact[];
  recordedScenarios: Iterable<string>;
  inputs: MatrixInputs;
}): MatrixReport {
  return {
    version: 1,
    generatedAt: new Date().toISOString(),
    artifactsRoot: input.artifactsRoot,
    latestPerScenario: input.latestPerScenario,
    scenarioFilter: input.scenarioFilter,
    totals: {
      artifacts: input.rows.length,
      pass: input.rows.filter((row) => row.status === "pass").length,
      behaviorMismatch: input.rows.filter((row) => row.status === "behavior_mismatch").length,
      infraFailure: input.rows.filter((row) => row.status === "infra_failure").length,
      scenarios: new Set(input.rows.map((row) => row.scenario)).size,
      sdkDistStale: input.rows.filter((row) => row.evidence.sdkDistStale).length,
      rustBaselineStale: input.rows.filter((row) => row.evidence.rustBaselineStale).length,
      rustBinaryMismatch: input.rows.filter(
        (row) => row.evidence.recordedRustBinarySha256 && !row.evidence.rustBinaryMatchesPinned,
      ).length,
      evidenceUnknown: input.rows.filter((row) => !row.evidence.recordedSdkDistHash).length,
      hintedClassifications: input.rows.filter((row) => row.classificationSource === "hint").length,
      contractStale: input.rows.filter((row) => row.contractStale === true).length,
      contractUnknown: input.rows.filter((row) => row.contractStale === null).length,
    },
    inputs: input.inputs,
    unpinnedRustBinaries: groupUnpinnedRustBinaries(input.rows, input.inputs),
    skipped: input.skipped,
    coverage: summarizeCoverage(input.recordedScenarios),
    rows: input.rows,
  };
}

export type UnpinnedRustBinary = {
  version: string | null;
  path: string | null;
  rows: number;
  pinnedVersion: boolean;
};

// A row whose Rust binary is not the pinned one is still recorded evidence, just
// evidence about a different build of the implementation. Grouping by the binary
// that ran keeps that limitation nameable in the report and in the exit code.
function groupUnpinnedRustBinaries(rows: MatrixRow[], inputs: MatrixInputs): UnpinnedRustBinary[] {
  const groups = new Map<string, UnpinnedRustBinary>();
  for (const row of rows) {
    const { recordedRustBinarySha256, rustBinaryMatchesPinned } = row.evidence;
    if (!recordedRustBinarySha256 || rustBinaryMatchesPinned) continue;
    const { recordedRustBinaryVersion, recordedRustBinaryPath } = row.evidence;
    const key = `${recordedRustBinaryVersion}::${recordedRustBinaryPath}`;
    const group = groups.get(key);
    if (group) {
      group.rows += 1;
    } else {
      groups.set(key, {
        version: recordedRustBinaryVersion,
        path: recordedRustBinaryPath,
        rows: 1,
        // Rust builds carry no reproducible hash, so an unchanged version with a
        // different sha is a rebuild of the pinned code, not a different baseline.
        pinnedVersion: Boolean(
          recordedRustBinaryVersion &&
            inputs.expectedRustBinaryVersion &&
            recordedRustBinaryVersion === inputs.expectedRustBinaryVersion,
        ),
      });
    }
  }
  return [...groups.values()].sort(
    (left, right) =>
      right.rows - left.rows || (left.version ?? "").localeCompare(right.version ?? ""),
  );
}

export function summarizeCoverage(recordedScenarios: Iterable<string>): MatrixCoverage {
  const recorded = new Set(recordedScenarios);
  const defined = scenarios.map((scenario) => scenario.name);
  const known = new Set(defined);
  const missing = defined.filter((name) => !recorded.has(name));
  const knownRecorded = [...recorded].filter((name) => known.has(name)).sort();
  const optIn = scenarios.filter((scenario) => scenario.optIn).length;
  return {
    defined: defined.length,
    approved: defined.length - optIn,
    optIn,
    recorded: knownRecorded,
    approvedRecorded: knownRecorded.filter((name) => !scenarioOptIn(name)),
    missing: missing.filter((name) => !scenarioOptIn(name)),
    recordedOptIn: knownRecorded.filter((name) => scenarioOptIn(name)),
    missingOptIn: missing.filter((name) => scenarioOptIn(name)),
  };
}

function scenarioOptIn(name: string): boolean {
  return scenarios.some((scenario) => scenario.name === name && scenario.optIn === true);
}

// Codes stay ordered by severity: a behaviour mismatch outranks an infrastructure
// failure, and the opt-in pinned-baseline gate sits last so it can only fail a run
// that would otherwise pass.
export function matrixExitCode(
  report: MatrixReport,
  options: { requirePinnedBaseline?: boolean } = {},
): number {
  if (report.totals.behaviorMismatch > 0) return 1;
  if (report.totals.infraFailure > 0) return 2;
  if (options.requirePinnedBaseline && report.totals.rustBinaryMismatch > 0) return 3;
  return 0;
}

export function renderMatrixMarkdown(report: MatrixReport): string {
  const lines = [
    "# sdktests offline replay matrix",
    "",
    `- Generated: ${report.generatedAt}`,
    `- Artifacts: ${report.artifactsRoot}`,
    `- Selection: ${report.latestPerScenario ? "latest artifact per scenario" : "every saved artifact"}${
      report.scenarioFilter ? ` (scenario ${report.scenarioFilter})` : ""
    }`,
    `- Totals: ${report.totals.artifacts} artifacts across ${report.totals.scenarios} scenarios; ` +
      `${report.totals.pass} pass, ${report.totals.behaviorMismatch} behavior_mismatch, ` +
      `${report.totals.infraFailure} infra_failure`,
    `- Skipped artifacts: ${report.skipped.length} (` +
      `${report.skipped.filter((entry) => entry.reason === "protocol-audit").length} protocol audits, ` +
      `${report.skipped.filter((entry) => entry.reason === "unpaired").length} unpaired recordings, ` +
      `${report.skipped.filter((entry) => entry.reason === "missing-contract").length} without a scenario contract)`,
    "",
    `- Scenario coverage: ${report.coverage.approvedRecorded.length} of ` +
      `${report.coverage.approved} approved scenarios have a paired recording; ` +
      `${report.coverage.missing.length} approved scenarios have no saved artifact`,
    `- Opt-in scenarios: ${report.coverage.recordedOptIn.length} recorded, ` +
      `${report.coverage.missingOptIn.length} not recorded`,
    `- Pinned inputs: Rust baseline ${report.inputs.rustBaseline ?? "unknown"}, ` +
      `SDK dist ${shortHash(report.inputs.sdkDistHash) || "unknown"}, ` +
      `expected Rust binary ${report.inputs.expectedRustBinaryVersion ?? "unknown version"} ` +
      `${shortHash(report.inputs.expectedRustBinarySha256) || "unknown"}`,
    `- Contract drift: ${countOf(report.totals.contractStale, "row")} recorded under an earlier ` +
      `scenario contract, ${countOf(report.totals.contractUnknown, "row")} without a judgeable contract`,
    `- Classification source: ${countOf(report.totals.hintedClassifications, "row")} labelled by a ` +
      `scenario mismatchClassification hint instead of the derived finding`,
    `- Evidence staleness: ${countOf(report.totals.sdkDistStale, "row")} recorded with a ` +
      `different SDK dist, ${countOf(report.totals.rustBaselineStale, "row")} against a different ` +
      `parity baseline, ${countOf(report.totals.rustBinaryMismatch, "row")} with a Rust binary ` +
      `that is not the pinned one, ${countOf(report.totals.evidenceUnknown, "row")} without ` +
      `recorded SDK evidence`,
    ...(report.totals.rustBinaryMismatch > 0
      ? [
          `- Unpinned Rust binaries: ${report.unpinnedRustBinaries
            .map(
              (binary) =>
                `${binary.version ?? "unknown version"} ` +
                `(${countOf(binary.rows, "row")}, ` +
                `${binary.pinnedVersion ? "rebuild" : "other baseline"})`,
            )
            .join(", ")}`,
        ]
      : []),
    "",
    "| scenario | status | classification | superseded | artifact |",
    "| --- | --- | --- | --- | --- |",
  ];
  for (const row of report.rows) {
    lines.push(
      `| ${row.scenario} | ${row.status} | ${row.classification}${row.classificationSource === "hint" ? " (hint)" : ""} | ` +
        `${row.superseded ? "yes" : "no"} | ` +
        `\`${path.basename(row.artifactDir)}\` |`,
    );
  }
  const contractRows = report.rows.filter((row) => row.contractStale === true);
  if (contractRows.length > 0) {
    lines.push("", "## Recorded under an earlier scenario contract", "");
    lines.push(
      "These recordings ran against a different `expected` block than `scenarios.ts` declares",
      "now, so their verdict does not apply to the current contract:",
      "",
    );
    for (const row of contractRows) {
      lines.push(
        `- ${row.scenario}: differs in ${row.contractDiffs.join(", ")} ` +
          `(artifact \`${path.basename(row.artifactDir)}\`)`,
      );
    }
    lines.push("", "Re-record these scenarios before citing them as parity.", "");
  }
  const hintedRows = report.rows.filter((row) => row.classificationSource === "hint");
  if (hintedRows.length > 0) {
    lines.push("", "## Labels declared by scenario hints", "");
    lines.push(
      "These classifications come from `mismatchClassification` in `scenarios.ts`, so they are",
      "author claims that override the derived finding. Remove the hint once the underlying",
      "difference is fixed or re-diagnosed.",
      "",
    );
    for (const row of hintedRows) {
      lines.push(`- ${row.scenario}: ${row.classification} (artifact \`${path.basename(row.artifactDir)}\`)`);
    }
  }
  const staleRows = report.rows.filter(
    (row) => row.evidence.sdkDistStale || row.evidence.rustBaselineStale,
  );
  if (staleRows.length > 0) {
    lines.push("", "## Recorded against different inputs", "");
    for (const row of staleRows) {
      const reasons = [
        row.evidence.sdkDistStale ? `SDK dist ${shortHash(row.evidence.recordedSdkDistHash)}` : null,
        row.evidence.rustBaselineStale
          ? `parity baseline ${row.evidence.recordedRustBaseline}`
          : null,
      ].filter((reason) => reason !== null);
      lines.push(`- ${row.scenario}: ${reasons.join(", ")} (artifact \`${path.basename(row.artifactDir)}\`)`);
    }
  }
  if (report.unpinnedRustBinaries.length > 0) {
    lines.push("", "## Recordings not produced by the pinned Rust binary", "");
    lines.push(
      "A passing recording proves parity only for the binary that ran. These rows were",
      "recorded with a Rust binary whose SHA-256 is not the pinned `rustE2EBinary` in",
      "`parity.json`, so they are evidence about that build and cannot be cited as parity",
      "against the pinned baseline:",
      "",
    );
    for (const binary of report.unpinnedRustBinaries) {
      const kind = binary.pinnedVersion
        ? "a rebuild of the pinned version, which Rust does not reproduce byte for byte"
        : "a different baseline version";
      lines.push(
        `- ${binary.version ?? "unknown version"} at ${binary.path ?? "no recorded path"}: ` +
          `${countOf(binary.rows, "row")} (${kind})`,
      );
    }
    lines.push("");
  }
  if (report.coverage.missing.length > 0) {
    lines.push("", "## Approved scenarios without a paired recording", "");
    for (const name of report.coverage.missing) lines.push(`- ${name}`);
  }
  if (report.coverage.missingOptIn.length > 0) {
    lines.push("", "## Opt-in scenarios without a paired recording", "");
    for (const name of report.coverage.missingOptIn) lines.push(`- ${name}`);
  }
  const mismatches = report.rows.filter((row) => row.status !== "pass");
  if (mismatches.length > 0) {
    lines.push("", "## Mismatches and infrastructure failures", "");
    for (const row of mismatches) {
      lines.push(
        `### ${row.scenario} (${row.status}, ${row.classification})`,
        "",
        `- Artifact: \`${row.artifactDir}\``,
        `- First mismatch: ${summarizeDetail(String(row.firstMismatch ?? "unknown"))}`,
        `- Contract: ${row.contractStale ? `differs from scenarios.ts in ${row.contractDiffs.join(", ")}` : "matches the scenario definition"}`,
        `- Evidence: SDK dist ${shortHash(row.evidence.recordedSdkDistHash) || "unrecorded"}` +
          `, parity baseline ${row.evidence.recordedRustBaseline ?? "unrecorded"}` +
          `, Rust baseline drift ${row.evidence.rustBaselineDrift ? "recorded" : "not recorded"}`,
        `- Replay: \`${row.reproCommand ?? "run-manifest.json is missing binary paths"}\``,
        "",
      );
    }
  }
  return `${lines.join("\n")}\n`;
}

// A check detail can be a whole stderr transcript: the Go failure in
// `command-empty-output` embeds its 350 KB request dump in the error message,
// which turned the markdown summary into a 363 KB file where the real cause was
// invisible. The human summary keeps the opening of the detail and points at the
// machine-readable copies, which stay complete.
function summarizeDetail(detail: string, limit = 400): string {
  const collapsed = detail.replace(/\s+/g, " ").trim();
  if (collapsed.length <= limit) return collapsed;
  const hidden = collapsed.length - limit;
  return `${collapsed.slice(0, limit)}... [${hidden} more characters in matrix.json and the artifact]`;
}

function countOf(count: number, noun: string): string {
  return `${count} ${noun}${count === 1 ? "" : "s"}`;
}

function shortHash(value: string | null): string | null {
  return value ? value.slice(0, 12) : null;
}

export function runMatrixReport(options: {
  artifactsRoot: string;
  latestPerScenario: boolean;
  scenario?: string | null;
  parityPath?: string;
  sdkPath?: string | null;
}): MatrixReportPaths {
  const scenarioFilter = options.scenario?.trim() ? options.scenario.trim() : null;
  const scan = scanArtifacts(options.artifactsRoot);
  const selected = selectMatrixEntries(scan.entries, {
    scenario: scenarioFilter,
    latestPerScenario: options.latestPerScenario,
  });
  if (selected.length === 0) {
    const detail = scenarioFilter ? ` for scenario ${scenarioFilter}` : "";
    throw new Error(`No saved Rust/Go sdktests artifacts${detail} in ${options.artifactsRoot}`);
  }
  const newest = new Map<string, string>();
  for (const entry of scan.entries) {
    const current = newest.get(entry.scenario);
    if (!current || current.localeCompare(entry.stamp) <= 0) newest.set(entry.scenario, entry.stamp);
  }
  const inputs = collectMatrixInputs({
    parityPath: options.parityPath,
    sdkPath: options.sdkPath,
    artifacts: scan.entries,
  });
  const rows = selected.map((entry) =>
    buildMatrixRow(entry, newest.get(entry.scenario) !== entry.stamp, inputs));
  const report = summarizeMatrix({
    rows,
    artifactsRoot: options.artifactsRoot,
    latestPerScenario: options.latestPerScenario,
    scenarioFilter,
    skipped: scan.skipped,
    recordedScenarios: scan.entries.map((entry) => entry.scenario),
    inputs,
  });
  const stamp = report.generatedAt.replaceAll(":", "").replaceAll(".", "");
  const directory = path.join(options.artifactsRoot, "matrix", `${stamp}-matrix`);
  const jsonPath = path.join(directory, "matrix.json");
  const markdownPath = path.join(directory, "matrix.md");
  writeJson(jsonPath, report);
  writeFileSync(markdownPath, renderMatrixMarkdown(report), "utf8");
  return { directory, jsonPath, markdownPath, report };
}
