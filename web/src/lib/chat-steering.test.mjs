import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { shouldSteerOnSubmit } from "./chat-steering.ts";

test("steering is limited to non-empty active-run drafts and preserves /btw", () => {
  assert.equal(shouldSteerOnSubmit(true, "focus on evidence"), true);
  assert.equal(shouldSteerOnSubmit(false, "focus on evidence"), false);
  assert.equal(shouldSteerOnSubmit(true, "  "), false);
  assert.equal(shouldSteerOnSubmit(true, "/btw explain this"), false);
  const page = readFileSync(new URL("../app/(main)/chat/page.tsx", import.meta.url), "utf8");
  assert.match(page, /api\.steerConversation\(conv\.id, msg\)/);
  assert.match(page, /onSteer=\{steer\}/);
  const api = readFileSync(new URL("./api.ts", import.meta.url), "utf8");
  assert.match(api, /\/conversations\/\$\{id\}\/steer/);
});
