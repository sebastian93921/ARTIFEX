import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

test("streaming output keeps the chat pinned to the latest message", () => {
  const page = readFileSync(new URL("../app/(main)/chat/page.tsx", import.meta.url), "utf8");
  assert.match(page, /if \(running\) \{\s*vp\.scrollTop = vp\.scrollHeight;\s*atBottomRef\.current = true;/);
  assert.match(page, /if \(atBottomRef\.current\) vp\.scrollTop = vp\.scrollHeight;/);
});
