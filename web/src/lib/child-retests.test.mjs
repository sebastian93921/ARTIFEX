import assert from "node:assert/strict";
import test from "node:test";
import {
  childRetestConversationHref,
  childRetestCounts,
  childRetestEvidence,
  childRetestFindingHref,
  childRetestIsActive,
  childRetestLabel,
  childRetestOrder,
  childRetestProgress,
  childRetestSignature,
  childRetestTone,
} from "./child-retests.ts";

function item(overrides) {
  return {
    id: 1,
    parent_conversation_id: 10,
    finding_id: "7",
    finding_title: "SQL injection",
    finding_severity: "high",
    position: 1,
    status: "pending",
    created_at: "2026-12-08T10:00:00Z",
    ...overrides,
  };
}

test("counts cover every queue status and tally completed verdicts", () => {
  const items = [
    item({ id: 1, status: "pending" }),
    item({ id: 2, status: "running", position: 2 }),
    item({ id: 3, status: "completed", verdict: "reproduced", position: 3 }),
    item({ id: 4, status: "completed", verdict: "fixed", position: 4 }),
    item({ id: 5, status: "completed", verdict: "inconclusive", position: 5 }),
    item({ id: 6, status: "failed", position: 6 }),
    item({ id: 7, status: "stopped", position: 7 }),
    item({ id: 8, status: "skipped", position: 8 }),
  ];
  const counts = childRetestCounts(items);
  assert.deepEqual(
    { total: counts.total, active: counts.active, done: counts.done },
    { total: 8, active: 2, done: 6 },
  );
  assert.deepEqual(
    [counts.pending, counts.running, counts.completed, counts.failed, counts.stopped, counts.skipped],
    [1, 1, 3, 1, 1, 1],
  );
  assert.deepEqual([counts.reproduced, counts.fixed, counts.inconclusive], [1, 1, 1]);
  assert.deepEqual(childRetestCounts([]), {
    total: 0,
    pending: 0,
    running: 0,
    completed: 0,
    failed: 0,
    stopped: 0,
    skipped: 0,
    active: 0,
    done: 0,
    reproduced: 0,
    fixed: 0,
    inconclusive: 0,
  });
});

test("progress reflects finished children and polling activity", () => {
  const items = [
    item({ id: 1, status: "completed", verdict: "reproduced" }),
    item({ id: 2, status: "running", position: 2 }),
    item({ id: 3, status: "pending", position: 3 }),
  ];
  assert.deepEqual(childRetestProgress(items), { done: 1, total: 3, percent: 33 });
  assert.deepEqual(childRetestProgress([]), { done: 0, total: 0, percent: 0 });
  assert.equal(childRetestIsActive(items[1]), true);
  assert.equal(childRetestIsActive(items[0]), false);
  assert.equal(items.some(childRetestIsActive), true, "an active row keeps the panel polling");
  assert.equal([item({ status: "completed" })].some(childRetestIsActive), false, "terminal rows stop polling");
});

test("request order is preserved by position and id", () => {
  const ordered = childRetestOrder([
    item({ id: 30, position: 3 }),
    item({ id: 10, position: 1 }),
    item({ id: 20, position: 2 }),
    item({ id: 21, position: 2 }),
  ]);
  assert.deepEqual(
    ordered.map((row) => row.id),
    [10, 20, 21, 30],
  );
  assert.deepEqual(
    ordered.map((row) => row.position),
    [1, 2, 2, 3],
  );
});

test("labels and tones prefer the verdict for completed retests", () => {
  assert.equal(childRetestLabel(item({ status: "completed", verdict: "reproduced" })), "reproduced");
  assert.equal(childRetestLabel(item({ status: "completed", verdict: "fixed" })), "fixed");
  assert.equal(childRetestLabel(item({ status: "completed", verdict: "inconclusive" })), "inconclusive");
  assert.equal(childRetestLabel(item({ status: "completed", verdict: "" })), "completed");
  assert.equal(childRetestLabel(item({ status: "skipped" })), "skipped");
  assert.equal(childRetestTone(item({ status: "completed", verdict: "reproduced" })), "destructive");
  assert.equal(childRetestTone(item({ status: "completed", verdict: "fixed" })), "secondary");
  assert.equal(childRetestTone(item({ status: "completed", verdict: "inconclusive" })), "outline");
  assert.equal(childRetestTone(item({ status: "running" })), "default");
  assert.equal(childRetestTone(item({ status: "failed" })), "destructive");
  assert.equal(childRetestTone(item({ status: "pending" })), "secondary");
  assert.equal(childRetestTone(item({ status: "stopped" })), "outline");
});

test("links point at the child conversation and the finding", () => {
  assert.equal(childRetestConversationHref(item({ conversation_id: 42 })), "/chat?c=42");
  assert.equal(childRetestConversationHref(item({})), null, "no child conversation, no link");
  assert.equal(childRetestConversationHref(item({ conversation_id: 0 })), null);
  assert.equal(childRetestFindingHref(item({ finding_id: "7" })), "/function/findings/detail?id=7");
  assert.equal(childRetestFindingHref(item({ finding_id: "a b" })), "/function/findings/detail?id=a%20b");
});

test("evidence previews report truncation without inventing text", () => {
  assert.deepEqual(childRetestEvidence(item({ evidence: "  proof  " })), { text: "proof", truncated: false });
  assert.deepEqual(childRetestEvidence(item({ evidence: "proof", evidence_truncated: true })), {
    text: "proof",
    truncated: true,
  });
  assert.deepEqual(childRetestEvidence(item({})), { text: "", truncated: false });
});

test("signatures only change when visible state changes", () => {
  const items = [item({ id: 1, status: "running" }), item({ id: 2, status: "pending", position: 2 })];
  assert.equal(childRetestSignature(items), "1:running:|2:pending:");
  const same = [item({ id: 1, status: "running", summary: "new text" }), item({ id: 2, status: "pending", position: 2 })];
  assert.equal(childRetestSignature(same), childRetestSignature(items), "summary edits alone do not force a refetch loop");
  const advanced = [item({ id: 1, status: "completed", verdict: "reproduced" }), item({ id: 2, status: "running", position: 2 })];
  assert.notEqual(childRetestSignature(advanced), childRetestSignature(items));
});
