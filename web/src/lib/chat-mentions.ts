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

// matchAgentToken resolves one bracketed token against the registry: the
// explicit agent#key form, a bare registry key, or an exact display name.
export function matchAgentToken(inner: string, agents: readonly AgentMentionOption[]): AgentMentionOption | null {
  const trimmed = inner.trim();
  const explicit = trimmed.startsWith("agent#");
  const rest = explicit ? trimmed.slice("agent#".length).trim() : trimmed;
  const space = rest.search(/[ \t]/);
  const key = space < 0 ? rest : rest.slice(0, space);
  if (/^[a-z][a-z0-9_]*$/.test(key)) {
    const byKey = agents.find((agent) => agent.key === key);
    if (byKey) return byKey;
  }
  if (!explicit) {
    const byName = agents.find((agent) => agent.name === trimmed);
    if (byName) return byName;
  }
  return null;
}

// parseAgentMentions returns the participant keys named in the message, in
// first-appearance order, using the same rules as the server.
export function parseAgentMentions(value: string, agents: readonly AgentMentionOption[]): string[] {
  const keys: string[] = [];
  if (!agents.length) return keys;
  for (const match of value.matchAll(agentTokenPattern)) {
    const agent = matchAgentToken(match[1], agents);
    if (agent && !keys.includes(agent.key)) keys.push(agent.key);
  }
  return keys;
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
