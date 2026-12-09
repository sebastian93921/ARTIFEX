import { stripAgentMentions } from "./chat-mentions.ts";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const agents = [
  { key: "alpha", name: "Alpha" },
  { key: "beta", name: "Beta" },
  { key: "gamma", name: "Shared" },
  { key: "delta", name: "Shared" },
];

test("resolved explicit agent#key tokens are stripped and the text is trimmed", () => {
  assert.equal(stripAgentMentions("  @[agent#alpha Alpha] summarise the report  ", agents), "summarise the report");
  assert.equal(stripAgentMentions("@[agent#beta Beta]", agents), "");
});

test("bare keys and unambiguous display names are stripped like the server", () => {
  assert.equal(stripAgentMentions("@[alpha] hello", agents), "hello");
  assert.equal(stripAgentMentions("@[Beta] hello", agents), "hello");
});

test("an explicit key still resolves when its display name is ambiguous", () => {
  assert.equal(stripAgentMentions("@[agent#gamma Shared] hello", agents), "hello");
});

test("ambiguous tokens stay as message text", () => {
  assert.equal(stripAgentMentions("@[Shared] hello", agents), "@[Shared] hello");
});

test("unresolvable tokens stay as message text", () => {
  assert.equal(stripAgentMentions("@[agent#missing Nope] hello", agents), "@[agent#missing Nope] hello");
  assert.equal(stripAgentMentions("@[Nobody] hello", agents), "@[Nobody] hello");
  assert.equal(stripAgentMentions("@[漏洞#12 x] hello", agents), "@[漏洞#12 x] hello");
});

test("a mention-only message strips to empty", () => {
  assert.equal(stripAgentMentions("@[agent#alpha Alpha] @[agent#beta Beta]", agents), "");
});

test("without a registry nothing is treated as a resolvable mention", () => {
  assert.equal(stripAgentMentions("  @[agent#alpha Alpha]  ", []), "@[agent#alpha Alpha]");
});

test("the preview dialog mints a fresh ticket on click, not the iframe's url", () => {
  const source = readFileSync(new URL("../components/artifact-card.tsx", import.meta.url), "utf8");
  assert.match(source, /await openPreviewTicket\(\s*\(\) => previewUrl\(conversationId, current\),/);
  assert.match(source, /onClick=\{\(\) => void openInNewPage\(\)\}/);
  assert.match(source, /openPreviewPage\(fresh\)/);
  assert.doesNotMatch(source, /onClick=\{\(\) => url && void openPreviewPage\(url\)\}/);
});

test("workspace-panel hides preview for download-only artifacts and downloads on name click", () => {
  const source = readFileSync(new URL("../components/workspace-panel.tsx", import.meta.url), "utf8");
  const rows = source.slice(source.indexOf("{artifacts.map("), source.indexOf("justify-between px-1 pb-1"));
  assert.match(rows, /const previewable = isPreviewable\(previewKindFor\(artifact\.name, artifact\.preview\)\);/);
  assert.match(rows, /if \(!previewable\) \{\s*void downloadArtifact\(artifact\);/);
  assert.match(rows, /\{previewable && \(\s*<button/);
  assert.equal(rows.match(/setPreviewOpen\(true\)/g)?.length, 1);
});
