import assert from "node:assert/strict";
import test from "node:test";
import { catalogs } from "../i18n/catalog.ts";
import { interpolate } from "../i18n/format.ts";
import {
  findingChatHref,
  findingChatPrompt,
  normalizeFindingId,
  retranslateFindingDraft,
  stableFindingId,
} from "./finding-chat.ts";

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
  assert.equal(findingChatHref({ finding_id: "618", id: "T-42" }), "/chat?finding=618");
  // No canonical row id: the action is hidden instead of linking to an empty param.
  assert.equal(findingChatHref({ id: "f-1" }), "");
  assert.equal(findingChatHref(null), "");
  // A padded URL id must not leak into the prompt the draft receives.
  assert.equal(findingChatPrompt(stableFindingId({ finding_id: "618", id: "0618" })), findingChatPrompt("618"));
});

test("the draft prompt is translated, so a zh client does not get English text", () => {
  const en = findingChatPrompt("618", (params) => interpolate(catalogs.en["interface.m3009"], params));
  const zh = findingChatPrompt("618", (params) => interpolate(catalogs.zh["interface.m3009"], params));
  assert.match(en, /#618/);
  assert.match(en, /Do not start a retest/);
  assert.match(zh, /#618/);
  assert.match(zh, /請勿啟動複測/);
  assert.notEqual(en, zh);
  // Both catalogs carry the key, so no locale falls back to a bare placeholder.
  assert.ok(catalogs.en["interface.m3009"]);
  assert.ok(catalogs.zh["interface.m3009"]);
});

test("a zh hard load re-translates an untouched prefill but never user edits", () => {
  const en = findingChatPrompt("618", (params) => interpolate(catalogs.en["interface.m3009"], params));
  const zh = findingChatPrompt("618", (params) => interpolate(catalogs.zh["interface.m3009"], params));
  // Untouched prefill: the late locale switch replaces it with the zh prompt.
  assert.equal(retranslateFindingDraft(en, en, zh), zh);
  // The user typed something: the draft wins and is left alone.
  assert.equal(retranslateFindingDraft(`${en} plus my note`, en, zh), `${en} plus my note`);
  // Already translated: stays as it is.
  assert.equal(retranslateFindingDraft(zh, zh, zh), zh);
});
