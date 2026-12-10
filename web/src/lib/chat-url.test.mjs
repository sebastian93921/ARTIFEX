import { consumeFindingParam, withoutChatParams } from "./chat-url.ts";
import assert from "node:assert/strict";
import test from "node:test";

test("?finding= is a one-shot prefill: it is consumed once and removed", () => {
  const first = consumeFindingParam("?finding=618");
  assert.equal(first.findingId, "618");
  assert.equal(first.search, "");

  // Remount (New conversation / selecting another thread) must not prefill again.
  const second = consumeFindingParam(first.search);
  assert.equal(second.findingId, "");
  assert.equal(second.search, "");
});

test("consuming ?finding= keeps every other chat parameter", () => {
  const consumed = consumeFindingParam("?finding=618&c=12&approval=1");
  assert.equal(consumed.findingId, "618");
  const params = new URLSearchParams(consumed.search);
  assert.equal(params.get("c"), "12");
  assert.equal(params.get("approval"), "1");
  assert.equal(params.has("finding"), false);
});

test("an empty ?finding= is consumed too, so the URL never keeps it", () => {
  const consumed = consumeFindingParam("?finding=");
  assert.equal(consumed.findingId, "");
  assert.equal(consumed.search, "");
  // Remounting with the cleaned search cannot prefill anything.
  assert.equal(consumeFindingParam(consumed.search).findingId, "");
});

test("a missing ?finding= never rewrites the URL", () => {
  const consumed = consumeFindingParam("?c=12");
  assert.equal(consumed.findingId, "");
  assert.equal(consumed.search, "?c=12");
  assert.equal(consumeFindingParam("").search, "");
});

test("selecting a conversation drops the one-shot params", () => {
  assert.equal(withoutChatParams("?finding=618&approval=1&c=12", ["approval", "finding"]), "?c=12");
  assert.equal(withoutChatParams("?finding=618&approval=1", ["approval", "finding"]), "");
  assert.equal(withoutChatParams("?c=12", ["approval", "finding"]), "?c=12");
});
