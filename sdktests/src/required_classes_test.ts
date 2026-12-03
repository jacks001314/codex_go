import assert from "node:assert/strict";
import test from "node:test";
import { scenarios } from "./scenarios.ts";

// The sdktests skill requires the scenario matrix to cover nine classes
// (SKILL.md, "设计场景矩阵"). Naming the representatives here keeps that claim
// machine-checked: renaming or deleting one of these scenarios fails this test
// instead of quietly shrinking the matrix the prose describes.
type RequiredClass = {
  id: string;
  title: string;
  scenarios: string[];
  // A class only opt-in scenarios can cover has to say why, so an unverified
  // provider-dependent path cannot pass as part of the unattended matrix.
  optInOnlyReason?: string;
};

const REQUIRED_CLASSES: RequiredClass[] = [
  {
    id: "single-turn-text",
    title: "thread creation, turn lifecycle, usage and final agent message",
    scenarios: ["streaming-smoke"],
  },
  {
    id: "streaming-events",
    title: "event types, required fields, started/completed order, terminal event",
    scenarios: ["streaming-smoke", "command-mixed-output"],
  },
  {
    id: "multi-turn-resume",
    title: "one thread across turns and a persisted thread ID restored by a later process",
    scenarios: ["persistent-resume", "resume-tool-success-continue", "resume-long-context-tools"],
  },
  {
    id: "workspace-read",
    title: "read a fixed fixture and answer with schema-constrained facts",
    scenarios: ["workspace-structured-read"],
  },
  {
    id: "file-write",
    title: "deterministic edits in a temporary workspace, compared by final tree and content",
    scenarios: ["workspace-file-write", "real-coding-modify", "apply-patch-absolute-path-success"],
  },
  {
    id: "command-execution",
    title: "network-free commands compared by command, status, exit code and output semantics",
    scenarios: ["command-mixed-output", "command-nonzero-exit", "command-stderr-output"],
  },
  {
    id: "config-mapping",
    title: "sandbox, approval policy, working directory, additional directories and config overrides",
    scenarios: [
      "working-directory-mapping",
      "additional-directory-read",
      "danger-full-access-write",
      "read-only-write-denied",
      "resume-tool-config-mapping",
    ],
  },
  {
    id: "input-types",
    title: "text, images when the environment supports them, and structured output",
    scenarios: ["local-image-input", "workspace-structured-read"],
  },
  {
    id: "interrupt-and-errors",
    title: "AbortSignal, invalid working directory, invalid schema, authentication or network failure",
    scenarios: [
      "abort-before-run",
      "invalid-working-directory",
      "invalid-output-schema",
      "auth-invalid-key",
    ],
  },
];

test("the required class list covers the nine skill classes exactly once", () => {
  assert.equal(REQUIRED_CLASSES.length, 9);
  assert.equal(new Set(REQUIRED_CLASSES.map((required) => required.id)).size, 9);
});

test("every required class names scenarios that exist", () => {
  const known = new Set(scenarios.map((scenario) => scenario.name));
  for (const required of REQUIRED_CLASSES) {
    assert.ok(required.scenarios.length > 0, `${required.id} lists no scenario`);
    for (const name of required.scenarios) {
      assert.ok(known.has(name), `${required.id} references undeclared scenario ${name}`);
    }
  }
});

test("every required class is reachable without opting in", () => {
  const optIn = new Map(scenarios.map((scenario) => [scenario.name, scenario.optIn === true]));
  const gaps = REQUIRED_CLASSES.filter(
    (required) =>
      !required.optInOnlyReason &&
      !required.scenarios.some((name) => optIn.get(name) === false),
  ).map((required) => required.id);
  assert.deepEqual(
    gaps,
    [],
    "a required class with only opt-in scenarios needs an optInOnlyReason",
  );
});
