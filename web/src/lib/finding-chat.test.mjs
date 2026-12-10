import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { findingChatPrompt } from "./finding-chat.ts";

test("finding Chat only prefills context and forbids automatic target actions", () => {
  const prompt = findingChatPrompt("618");
  assert.match(prompt, /#618/);
  assert.match(prompt, /severity, evidence and remediation/);
  assert.match(prompt, /Do not start a retest or probe the target/);
  assert.equal(findingChatPrompt("  "), "");
  const detail = readFileSync(new URL("../app/(main)/function/findings/detail/page.tsx", import.meta.url), "utf8");
  assert.match(detail, /\/chat\?finding=\$\{encodeURIComponent\(id\)\}/);
  assert.match(detail, /interface\.m3006/);
  assert.match(detail, /flex flex-row items-center justify-between/);
  const chat = readFileSync(new URL("../app/(main)/chat/page.tsx", import.meta.url), "utf8");
  assert.match(chat, /findingChatPrompt\(findingId \?\? ""\)/);
});
