import assert from "node:assert/strict";
import test from "node:test";
import {
  MAX_CHAT_PARTICIPANTS,
  agentMentionToken,
  draftParticipantIssue,
  mentionKinds,
  mentionKindsWithAgents,
  mentionSearch,
  parseAgentMentions,
  scanAgentMentions,
  selectedMentions,
} from "./chat-mentions.ts";

const registry = [
  { key: "pentester", name: "Penetration Tester" },
  { key: "retester", name: "Finding retest" },
];

test("the agent category is offered only where a registry is supplied", () => {
  assert.equal(mentionKinds.length, 9);
  assert.equal(mentionSearch("").categories.length, 9);
  assert.equal(mentionSearch("", mentionKindsWithAgents).categories.length, 10);
  const agents = mentionSearch("a", mentionKindsWithAgents).categories.find((kind) => kind.kind === "agent");
  assert.equal(agents?.wire, "agent");
  // Selecting the category then typing filters the local registry.
  assert.deepEqual(mentionSearch("agent Pent", mentionKindsWithAgents), { kind: "agent", query: "Pent", categories: [] });
});

test("agent tokens roundtrip the registry key and stay removable", () => {
  const token = agentMentionToken({ key: "pentester", name: "Penetration [Tester]" });
  assert.equal(token, "@[agent#pentester Penetration （Tester）]");
  const value = `Compare ${token} with @[\u6f0f\u6d1e#12 SQL injection] and ${agentMentionToken(registry[1])}`;
  const selected = selectedMentions(value);
  assert.equal(selected.length, 3);
  assert.deepEqual(
    selected.map((item) => item.start),
    [...selected.map((item) => item.start)].sort((a, b) => a - b),
    "chips stay in text order",
  );
  assert.match(selected[0].label, /^Agent · Penetration （Tester）/);
  assert.match(selected[1].label, /^Vulnerability #12 · SQL injection$/);
  // Removing the first chip leaves the neighbours untouched.
  const next = value.slice(0, selected[0].start) + value.slice(selected[0].start + selected[0].token.length);
  assert.deepEqual(
    selectedMentions(next).map((item) => item.token),
    [selected[1].token, selected[2].token],
  );
});

test("participants resolve from keys and exact names only", () => {
  assert.deepEqual(parseAgentMentions("@[agent#pentester] and @[Finding retest] review", registry), ["pentester", "retester"]);
  assert.deepEqual(parseAgentMentions("@[retester] @[pentester] go", registry), ["retester", "pentester"]);
  assert.deepEqual(parseAgentMentions("@[penetration tester] lower case is not a name match", registry), []);
  assert.deepEqual(parseAgentMentions("@[Some Other Agent] text @[agent#pentester] keep", registry), ["pentester"]);
  assert.deepEqual(parseAgentMentions("@[agent#pentester] @[agent#pentester]", registry), ["pentester"], "duplicates collapse");
  assert.deepEqual(parseAgentMentions("no mentions here", registry), []);
  assert.deepEqual(parseAgentMentions("@[agent#pentester]", []), [], "no registry, no participants");
});

const duplicatedNames = [
  { key: "alpha", name: "Shared Name" },
  { key: "beta", name: "Shared Name" },
  { key: "gamma", name: "Gamma" },
  { key: "delta", name: "Delta" },
  { key: "epsilon", name: "Epsilon" },
];

test("ambiguous exact display names never fall back to the first agent", () => {
  assert.deepEqual(parseAgentMentions("@[Shared Name] review", duplicatedNames), []);
  const scan = scanAgentMentions("@[Shared Name] and @[gamma]", duplicatedNames);
  assert.deepEqual(scan.keys, ["gamma"]);
  assert.deepEqual(scan.ambiguous, ["Shared Name"]);
  assert.equal(draftParticipantIssue(scan), "ambiguous", "the composer blocks creation before it happens");
  // The explicit key form stays unambiguous even when names collide.
  assert.deepEqual(parseAgentMentions("@[agent#alpha] @[agent#beta]", duplicatedNames), ["alpha", "beta"]);
  assert.equal(draftParticipantIssue(scanAgentMentions("@[agent#alpha]", duplicatedNames)), null);
  // A bare registry key still wins over a display name, as on the server.
  assert.deepEqual(parseAgentMentions("@[gamma]", duplicatedNames), ["gamma"]);
});

test("four distinct draft mentions are rejected before a conversation is created", () => {
  const three = scanAgentMentions("@[agent#alpha] @[agent#beta] @[agent#gamma]", duplicatedNames);
  assert.equal(MAX_CHAT_PARTICIPANTS, 3);
  assert.deepEqual(three.keys, ["alpha", "beta", "gamma"]);
  assert.equal(draftParticipantIssue(three), null);

  const four = scanAgentMentions("@[agent#alpha] @[agent#beta] @[agent#gamma] @[agent#delta]", duplicatedNames);
  assert.deepEqual(four.keys, ["alpha", "beta", "gamma", "delta"]);
  assert.equal(draftParticipantIssue(four), "too_many", "the draft is validated before createConversation");
  // A collision is reported before the participant bound so the user fixes the name.
  const mixed = scanAgentMentions("@[Shared Name] @[alpha] @[beta] @[gamma]", duplicatedNames);
  assert.equal(draftParticipantIssue(mixed), "ambiguous");
  assert.equal(draftParticipantIssue(mixed, 4), "ambiguous");
});
