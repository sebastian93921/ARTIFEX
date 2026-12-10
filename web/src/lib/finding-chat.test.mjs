import { findingChatPrompt, normalizeFindingId, stableFindingId } from "./finding-chat.ts";
import assert from "node:assert/strict";
import test from "node:test";

test("finding Chat only prefills context and forbids automatic target actions", () => {
  const prompt = findingChatPrompt("618");
  assert.match(prompt, /#618/);
  assert.match(prompt, /severity, evidence and remediation/);
  assert.match(prompt, /Do not start a retest or probe the target/);
  assert.equal(findingChatPrompt("  "), "");
});

test("finding Chat rejects anything that is not a canonical positive row id", () => {
  for (const bad of ["", "   ", "0618", "+618", "-618", "618.0", "618a", "#618", "1e3"]) {
    assert.equal(normalizeFindingId(bad), "", `accepted ${JSON.stringify(bad)}`);
    assert.equal(findingChatPrompt(bad), "", `prefilled from ${JSON.stringify(bad)}`);
  }
  assert.equal(normalizeFindingId(" 618 "), "618");
  assert.equal(normalizeFindingId(null), "");
});

test("the Chat link uses the canonical findings-table id, not the raw URL id", () => {
  assert.equal(stableFindingId({ finding_id: "618", id: "T-42" }), "618");
  assert.equal(stableFindingId({ id: "T-42" }), "");
  assert.equal(stableFindingId({ finding_id: "0618", id: "618" }), "");
  assert.equal(stableFindingId(null), "");
  // A padded URL id must not leak into the prompt the draft receives.
  assert.equal(findingChatPrompt(stableFindingId({ finding_id: "618", id: "0618" })), findingChatPrompt("618"));
});
