import {
  buildChainAnalysisRequest,
  CHAIN_ANALYST_KEY,
  canChainAnalyzeFinding,
  chainAnalysisHref,
  chainAnalysisIsActive,
  chainAnalysisSignature,
  chainAnalysisState,
  chainAnalysisSubmitAllowed,
  chainFindingCandidates,
  chainFindingLabel,
  chainLinkTone,
  chainReportPath,
  chainResultCounts,
  defaultChainParticipants,
  MAX_CHAIN_RELATED_FINDINGS,
  toggleChainParticipant,
} from "./chain-analysis.ts";
import assert from "node:assert/strict";
import test from "node:test";

function agent(overrides) {
  return {
    id: overrides.key,
    key: overrides.key,
    name: overrides.key,
    role: "assistant",
    builtin: false,
    enabled: true,
    ...overrides,
  };
}

function finding(overrides) {
  return {
    id: overrides.id ?? "10",
    finding_id: overrides.finding_id ?? String(overrides.id ?? "10"),
    vulnclass: "sqli",
    name: "",
    severity: "high",
    status: "pending",
    summary: "summary",
    evidence: "evidence",
    ts: "2026-12-08T10:00:00Z",
    ...overrides,
  };
}

test("default participants prefer the penetration tester, then the retest agent", () => {
  const registry = [
    agent({ key: CHAIN_ANALYST_KEY, builtin: true }),
    agent({ key: "retester", builtin: true }),
    agent({ key: "worker", builtin: true, role: "worker" }),
    agent({ key: "pentest", builtin: true }),
    agent({ key: "auto", builtin: true }),
  ];
  assert.deepEqual(defaultChainParticipants(registry), [CHAIN_ANALYST_KEY, "pentest"]);
  registry[3] = agent({ key: "pentest", builtin: true, enabled: false });
  assert.deepEqual(defaultChainParticipants(registry), [CHAIN_ANALYST_KEY, "retester"]);
  assert.deepEqual(defaultChainParticipants(registry.filter((item) => item.key !== "retester")), [
    CHAIN_ANALYST_KEY,
    "auto",
  ]);
  assert.deepEqual(defaultChainParticipants([agent({ key: CHAIN_ANALYST_KEY })]), [CHAIN_ANALYST_KEY]);
});

test("participant selection keeps the analyst first and never exceeds the A2A cap", () => {
  let keys = [CHAIN_ANALYST_KEY, "pentest"];
  keys = toggleChainParticipant(keys, "retester");
  assert.deepEqual(keys, [CHAIN_ANALYST_KEY, "pentest", "retester"]);
  keys = toggleChainParticipant(keys, "auto");
  assert.deepEqual(keys, [CHAIN_ANALYST_KEY, "pentest", "retester"], "cap must hold");
  keys = toggleChainParticipant(keys, "pentest");
  assert.deepEqual(keys, [CHAIN_ANALYST_KEY, "retester"]);
  keys = toggleChainParticipant(keys, CHAIN_ANALYST_KEY);
  assert.deepEqual(keys, [CHAIN_ANALYST_KEY, "retester"], "the analyst cannot be removed");
});

test("candidate findings exclude and rank against the source finding", () => {
  const source = finding({ id: "1", task_id: "t1", severity: "medium" });
  const rows = [
    source,
    finding({ id: "2", task_id: "t2", severity: "critical", ts: "2026-12-01T00:00:00Z" }),
    finding({ id: "3", task_id: "t1", severity: "low", ts: "2026-12-02T00:00:00Z" }),
    finding({ id: "4", task_id: "t2", severity: "high", ts: "2026-12-03T00:00:00Z" }),
    finding({ id: "4", task_id: "t2", severity: "high" }), // duplicate row
  ];
  const candidates = chainFindingCandidates(rows, "1");
  assert.deepEqual(
    candidates.map((item) => item.finding_id),
    ["3", "2", "4"],
    "same task first, then severity, with duplicates removed",
  );
  assert.equal(
    candidates.some((item) => item.finding_id === "1"),
    false,
  );
  const missingSource = chainFindingCandidates([finding({ id: "9" })], "404");
  assert.deepEqual(
    missingSource.map((item) => item.finding_id),
    ["9"],
  );
});

test("a request body is only built from complete, bounded selections", () => {
  const ok = buildChainAnalysisRequest({
    findingId: "1",
    relatedFindingIds: ["2", "2", "1", "3"],
    participants: [CHAIN_ANALYST_KEY, "pentest"],
    notes: "  correlate  ",
  });
  assert.deepEqual(ok.body, {
    finding_ids: ["2", "3"],
    notes: "correlate",
    participants: [CHAIN_ANALYST_KEY, "pentest"],
  });
  assert.equal(ok.error, undefined);

  assert.equal(
    buildChainAnalysisRequest({ findingId: "", relatedFindingIds: [], participants: [] }).error,
    "invalid-finding",
  );
  assert.equal(
    buildChainAnalysisRequest({
      findingId: "1",
      relatedFindingIds: [" "],
      participants: [CHAIN_ANALYST_KEY, "pentest"],
    }).error,
    "invalid-related",
  );
  const tooMany = Array.from({ length: MAX_CHAIN_RELATED_FINDINGS + 1 }, (_, index) => String(index + 2));
  assert.equal(
    buildChainAnalysisRequest({
      findingId: "1",
      relatedFindingIds: tooMany,
      participants: [CHAIN_ANALYST_KEY, "pentest"],
    }).error,
    "too-many-findings",
  );
  assert.equal(
    buildChainAnalysisRequest({ findingId: "1", relatedFindingIds: [], participants: ["pentest"] }).error,
    "analyst-required",
  );
  assert.equal(
    buildChainAnalysisRequest({ findingId: "1", relatedFindingIds: [], participants: [CHAIN_ANALYST_KEY] }).error,
    "specialist-required",
  );
  assert.equal(
    buildChainAnalysisRequest({
      findingId: "1",
      relatedFindingIds: [],
      participants: [CHAIN_ANALYST_KEY, "pentest", "retester", "auto"],
    }).error,
    "too-many-participants",
  );
  assert.equal(
    buildChainAnalysisRequest({
      findingId: "1",
      relatedFindingIds: [],
      participants: [CHAIN_ANALYST_KEY, "pentest"],
      notes: "文".repeat(4001),
    }).error,
    "notes-too-long",
  );
});

test("nothing is submitted without confirmation", () => {
  const base = {
    findingId: "1",
    relatedFindingIds: ["2"],
    participants: [CHAIN_ANALYST_KEY, "pentest"],
    notes: "",
  };
  assert.equal(chainAnalysisSubmitAllowed({ ...base, confirmed: false, submitting: false }), false);
  assert.equal(chainAnalysisSubmitAllowed({ ...base, confirmed: true, submitting: true }), false);
  assert.equal(chainAnalysisSubmitAllowed({ ...base, confirmed: true, submitting: false }), true);
  assert.equal(
    chainAnalysisSubmitAllowed({ ...base, participants: [CHAIN_ANALYST_KEY], confirmed: true, submitting: false }),
    false,
  );
  assert.equal(chainAnalysisSubmitAllowed({ ...base, findingId: "", confirmed: true, submitting: false }), false);
});

test("chain output state handles missing conclusions and partial results", () => {
  assert.equal(chainAnalysisState(null), "none");
  assert.equal(chainAnalysisState({ status: "running", result: null }), "running");
  assert.equal(chainAnalysisState({ status: "completed", result: null }), "failed");
  assert.equal(
    chainAnalysisState({ status: "completed", result: { links: [], preconditions: [], severity: {}, summary: "" } }),
    "completed",
  );
  assert.equal(chainAnalysisState({ status: "stopped", result: { links: [], summary: "partial" } }), "stopped");
  assert.equal(chainAnalysisIsActive({ status: "pending", result: null }), true);
  assert.equal(chainAnalysisIsActive({ status: "completed", result: null }), false);
});

test("link counts, tones and signatures are stable", () => {
  const result = {
    links: [
      { from_finding_id: 1, to_finding_id: 2, status: "verified" },
      { from_finding_id: 2, to_finding_id: 3, status: "potential" },
      { from_finding_id: 3, to_finding_id: 4, status: "blocked" },
      { from_finding_id: 4, to_finding_id: 5, status: "verified" },
    ],
    preconditions: [],
    severity: { recommended: "high", rationale: "impact" },
    summary: "s",
  };
  assert.deepEqual(chainResultCounts(result), { total: 4, verified: 2, potential: 1, blocked: 1 });
  assert.deepEqual(chainResultCounts(null), { total: 0, verified: 0, potential: 0, blocked: 0 });
  assert.equal(chainLinkTone("verified"), "default");
  assert.equal(chainLinkTone("potential"), "secondary");
  assert.equal(chainLinkTone("blocked"), "outline");
  assert.equal(chainAnalysisSignature({ id: 7, status: "running", result: null, error: "" }), "7:running:no-result:");
  assert.equal(chainAnalysisSignature(null), "");
});

test("links and reports only open for a linked, completed analysis", () => {
  assert.equal(chainAnalysisHref({ conversation_id: 12 }), "/chat?c=12");
  assert.equal(chainAnalysisHref({ conversation_id: null }), null);
  assert.equal(chainAnalysisHref(null), null);
  assert.equal(
    chainReportPath({
      status: "completed",
      result: { links: [], preconditions: [], severity: {}, summary: "", report_path: "reports/chain.html" },
    }),
    "reports/chain.html",
  );
  assert.equal(
    chainReportPath({
      status: "running",
      result: { links: [], preconditions: [], severity: {}, summary: "", report_path: "reports/chain.html" },
    }),
    null,
    "a partial report is not final",
  );
  assert.equal(
    chainReportPath({ status: "completed", result: { links: [], preconditions: [], severity: {}, summary: "" } }),
    null,
  );
});

test("the action gate matches Retest and excludes inherited findings", () => {
  const owned = finding({ id: "1", finding_id: "11" });
  assert.equal(canChainAnalyzeFinding(owned), true);
  assert.equal(canChainAnalyzeFinding({ ...owned, inherited: true }), false);
  assert.equal(canChainAnalyzeFinding({ ...owned, finding_id: undefined }), false);
  assert.equal(chainFindingLabel({ ...owned, name: "" }, "fallback"), "sqli");
  assert.equal(chainFindingLabel({ ...owned, name: "" }, "fallback"), "sqli");
});
