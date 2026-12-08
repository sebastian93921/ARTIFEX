import { openPreviewTicket } from "./conversation-workspace.ts";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

test("a preview click awaits the ticket before opening a new page", async () => {
  const calls = [];
  let release;
  const ticket = new Promise((resolve) => {
    release = resolve;
  });
  const opening = openPreviewTicket(
    () => ticket,
    (...args) => calls.push(args),
  );
  // Nothing is opened while the ticket request is still in flight.
  assert.deepEqual(calls, []);
  release("https://example.test/preview?ticket=abc");
  await opening;
  assert.deepEqual(calls, [["https://example.test/preview?ticket=abc", "_blank", "noopener,noreferrer"]]);
});

test("the default opener goes through window.open with noopener and noreferrer", async () => {
  const calls = [];
  const previousWindow = globalThis.window;
  globalThis.window = {
    open: (...args) => {
      calls.push(args);
      return null;
    },
  };
  try {
    await openPreviewTicket(async () => "https://example.test/preview?ticket=xyz");
  } finally {
    if (previousWindow === undefined) delete globalThis.window;
    else globalThis.window = previousWindow;
  }
  assert.deepEqual(calls, [["https://example.test/preview?ticket=xyz", "_blank", "noopener,noreferrer"]]);
});

test("a failed ticket request rejects and never opens a dead page", async () => {
  const calls = [];
  await assert.rejects(
    openPreviewTicket(
      async () => {
        throw new Error("preview ticket expired");
      },
      (...args) => calls.push(args),
    ),
    /preview ticket expired/,
  );
  assert.deepEqual(calls, []);
});

test("chain result view opens the report through the ticket helper, never an href", () => {
  const source = readFileSync(new URL("../components/chain-result-view.tsx", import.meta.url), "utf8");
  assert.match(source, /openPreviewTicket\(/);
  assert.doesNotMatch(source, /href=\{api\.conversationFilePreviewUrl/);
});
