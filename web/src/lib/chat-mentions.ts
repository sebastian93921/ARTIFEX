import { translate } from "../i18n/runtime.ts";

// Legacy wire labels remain stable for backend compatibility and existing user messages.
export const mentionKinds = [
  { kind: "finding", get label() { return translate("interface.m0526"); }, wire: "\u6f0f\u6d1e", alias: "finding" },
  { kind: "asset", get label() { return translate("interface.m0222"); }, wire: "\u8d44\u4ea7", alias: "asset" },
  { kind: "company", get label() { return translate("interface.m0217"); }, wire: "\u4f01\u4e1a", alias: "company" },
  { kind: "endpoint", get label() { return translate("interface.m0218"); }, wire: "\u63a5\u53e3", alias: "api" },
  { kind: "ip", label: "IP", wire: "IP", alias: "ip" },
  { kind: "app", get label() { return translate("interface.m0144"); }, wire: "\u5e94\u7528", alias: "app" },
  { kind: "root_domain", get label() { return translate("interface.m0232"); }, wire: "\u57df\u540d", alias: "domain" },
  { kind: "subdomain", get label() { return translate("interface.m0143"); }, wire: "\u5b50\u57df\u540d", alias: "subdomain" },
  { kind: "service", get label() { return translate("interface.m0145"); }, wire: "\u670d\u52a1", alias: "service" },
] as const;

// Agents are selected from the server-provided registry, never resolved from free
// text: a token counts only when its key or display name matches that registry.
export const agentMentionKind = {
  kind: "agent",
  get label() {
    return translate("interface.m2895");
  },
  wire: "agent",
  alias: "agent",
} as const;

export const mentionKindsWithAgents = [...mentionKinds, agentMentionKind];

export type MentionKind = (typeof mentionKinds)[number]["kind"] | "agent";
export type MentionKindEntry = { kind: MentionKind; readonly label: string; wire: string; alias: string };
export interface ChatMention {
  kind: MentionKind;
  id: number;
  label: string;
  description: string;
}

// Registry entries the composer may offer as participants.
export interface AgentMentionOption {
  key: string;
  name: string;
}

// Mirrors server/chat_participants.go: a joint conversation holds 2–3 agents.
export const MAX_CHAT_PARTICIPANTS = 3;

// The server rejects a name shared by several agents; the composer mirrors the
// concise message because the mention picker has no catalog entry for it.
export const AMBIGUOUS_AGENT_MENTION_MESSAGE = "Ambiguous agent name; mention it as @[agent#key]";

export function activeMention(value: string, caret: number) {
  const before = value.slice(0, caret);
  const start = before.lastIndexOf("@");
  if (start < 0 || (start > 0 && /[\w.+/-]/.test(before[start - 1]))) return null;
  const query = before.slice(start + 1);
  if (/[[\]\r\n@]/.test(query) || query.length > 220) return null;
  return { start, end: caret, query };
}

export function mentionSearch(query: string, kinds: readonly MentionKindEntry[] = mentionKinds) {
  const text = query.trimStart().toLowerCase();
  for (const item of kinds) {
    for (const alias of [item.label.toLowerCase(), item.wire.toLowerCase(), item.alias]) {
      if (text === alias || text.startsWith(`${alias} `) || (/[^a-z]/.test(alias) && text.startsWith(alias))) {
        return { kind: item.kind, query: query.trimStart().slice(alias.length).trim(), categories: [] as MentionKindEntry[] };
      }
    }
  }
  const categories = kinds.filter(
    (item) => item.label.toLowerCase().startsWith(text) || item.wire.toLowerCase().startsWith(text) || item.alias.startsWith(text),
  );
  return { kind: "" as MentionKind | "", query: query.trim(), categories };
}

export function mentionToken(item: ChatMention) {
  const kind = mentionKinds.find((entry) => entry.kind === item.kind)?.wire ?? "\u8d44\u4ea7";
  const label = item.label
    .replace(/[[\]]/g, (char) => (char === "[" ? "（" : "）"))
    .replace(/\s+/g, " ")
    .slice(0, 100);
  return `@[${kind}#${item.id} ${label}]`;
}

// agentMentionToken renders the participant token the composer inserts.
export function agentMentionToken(agent: AgentMentionOption) {
  const label = agent.name
    .replace(/[[\]]/g, (char) => (char === "[" ? "（" : "）"))
    .replace(/\s+/g, " ")
    .slice(0, 100);
  return `@[agent#${agent.key} ${label || agent.key}]`;
}

const agentTokenPattern = /@\[([^\[\]\r\n]{1,120})\]/g;

type AgentTokenResolution = { agent: AgentMentionOption } | { ambiguous: string } | null;

// resolveAgentToken resolves one bracketed token against the registry: the
// explicit agent#key form, a bare registry key, or an exact display name. A name
// shared by several agents is ambiguous and never falls back to the first match.
function resolveAgentToken(inner: string, agents: readonly AgentMentionOption[]): AgentTokenResolution {
  const trimmed = inner.trim();
  const explicit = trimmed.startsWith("agent#");
  const rest = explicit ? trimmed.slice("agent#".length).trim() : trimmed;
  const space = rest.search(/[ \t]/);
  const key = space < 0 ? rest : rest.slice(0, space);
  if (/^[a-z][a-z0-9_]*$/.test(key)) {
    const byKey = agents.filter((agent) => agent.key === key);
    if (byKey.length === 1) return { agent: byKey[0] };
    if (byKey.length > 1) return { ambiguous: key };
  }
  if (!explicit) {
    const byName = agents.filter((agent) => agent.name === trimmed);
    if (byName.length === 1) return { agent: byName[0] };
    if (byName.length > 1) return { ambiguous: trimmed };
  }
  return null;
}

// matchAgentToken resolves one bracketed token, returning null for unknown or
// ambiguous text so it stays plain message content.
export function matchAgentToken(inner: string, agents: readonly AgentMentionOption[]): AgentMentionOption | null {
  const resolution = resolveAgentToken(inner, agents);
  return resolution && "agent" in resolution ? resolution.agent : null;
}

export interface AgentMentionScan {
  // Distinct resolved participant keys, in first-appearance order.
  keys: string[];
  // Bare display names that matched more than one agent. The composer rejects
  // these until the user switches to the explicit agent#key form.
  ambiguous: string[];
}

export function scanAgentMentions(value: string, agents: readonly AgentMentionOption[]): AgentMentionScan {
  const scan: AgentMentionScan = { keys: [], ambiguous: [] };
  if (!agents.length) return scan;
  for (const match of value.matchAll(agentTokenPattern)) {
    const resolution = resolveAgentToken(match[1], agents);
    if (!resolution) continue;
    if ("ambiguous" in resolution) {
      if (!scan.ambiguous.includes(resolution.ambiguous)) scan.ambiguous.push(resolution.ambiguous);
      continue;
    }
    if (!scan.keys.includes(resolution.agent.key)) scan.keys.push(resolution.agent.key);
  }
  return scan;
}

// stripAgentMentions removes every agent token that resolves, mirroring the
// server's strip: a mention-only draft then reads as empty here, not as a 400.
export function stripAgentMentions(value: string, agents: readonly AgentMentionOption[]): string {
  if (!agents.length) return value.trim();
  return value
    .replace(agentTokenPattern, (token, inner: string) => (matchAgentToken(inner, agents) ? "" : token))
    .trim();
}

// parseAgentMentions returns the participant keys named in the message, in
// first-appearance order, using the same rules as the server.
export function parseAgentMentions(value: string, agents: readonly AgentMentionOption[]): string[] {
  return scanAgentMentions(value, agents).keys;
}

export type DraftParticipantIssue = "ambiguous" | "too_many";

// draftParticipantIssue validates a not-yet-created conversation's roster, so a
// rejected draft never leaves an empty conversation behind.
export function draftParticipantIssue(
  scan: AgentMentionScan,
  max = MAX_CHAT_PARTICIPANTS,
): DraftParticipantIssue | null {
  if (scan.ambiguous.length > 0) return "ambiguous";
  if (scan.keys.length > max) return "too_many";
  return null;
}

export function selectedMentions(value: string) {
  const selected = [
    ...value.matchAll(/@\[(\u6f0f\u6d1e|\u8d44\u4ea7|\u4f01\u4e1a|\u63a5\u53e3|IP|\u5e94\u7528|\u57df\u540d|\u5b50\u57df\u540d|\u670d\u52a1)#([0-9]+)(?: ([^\]\r\n]*))?\]/g),
  ].map((match) => ({
    token: match[0],
    label: `${mentionKinds.find((item) => item.wire === match[1])?.label ?? match[1]} #${match[2]}${match[3] ? ` · ${match[3]}` : ""}`,
    start: match.index,
  }));
  for (const match of value.matchAll(agentTokenPattern)) {
    const inner = match[1].trim();
    if (!inner.startsWith("agent#")) continue;
    const rest = inner.slice("agent#".length).trim();
    const space = rest.search(/[ \t]/);
    const key = space < 0 ? rest : rest.slice(0, space);
    if (!/^[a-z][a-z0-9_]*$/.test(key)) continue;
    const label = space < 0 ? key : rest.slice(space + 1).trim() || key;
    selected.push({ token: match[0], label: `${translate("interface.m2896")} · ${label}`, start: match.index });
  }
  return selected.sort((a, b) => a.start - b.start);
}
