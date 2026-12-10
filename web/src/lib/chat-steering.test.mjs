import { restoreSteeringDraft, shouldSteerOnSubmit } from "./chat-steering.ts";
import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";

test("steering is limited to non-empty active-run drafts and preserves /btw", () => {
  assert.equal(shouldSteerOnSubmit(true, "focus on evidence"), true);
  assert.equal(shouldSteerOnSubmit(false, "focus on evidence"), false);
  assert.equal(shouldSteerOnSubmit(true, "  "), false);
  assert.equal(shouldSteerOnSubmit(true, "/btw explain this"), false);
  assert.equal(shouldSteerOnSubmit(true, "/btwon't"), true);
});

test("a failed steer restores the draft only when nothing new was typed", () => {
  assert.equal(restoreSteeringDraft("", "focus on evidence"), "focus on evidence");
  assert.equal(restoreSteeringDraft("   ", "focus on evidence"), "focus on evidence");
  assert.equal(restoreSteeringDraft("new thought", "focus on evidence"), "new thought");
});

test("the running Steer control is icon-only with an accessible label", () => {
  const page = readFileSync(new URL("../app/(main)/chat/page.tsx", import.meta.url), "utf8");
  assert.match(page, /<SendHorizontalIcon className="size-4" \/>/);
  assert.match(page, /size="icon" variant="outline" onClick=\{onSteer\}/);
  assert.match(page, /aria-label=\{swt\("interface\.m3007"\)\}/);
});
