// Pure helpers for the Chain analysis dialog, finding/list action and chat
// panel. Keeping the participant, candidate and output rules here makes them
// testable without a DOM, and the dialog only calls the API after confirmation.
import type { Agent, ChainAnalysis, ChainAnalysisResult, ChainLinkStatus, Finding } from "@/lib/types";

export const CHAIN_ANALYST_KEY = "chain_analyst";
export const MAX_CHAIN_PARTICIPANTS = 3;
// Mirrors db.MaxChainAnalysisFindings: the selected related findings, excluding
// the source finding the action was started from.
export const MAX_CHAIN_RELATED_FINDINGS = 9;

const SEVERITY_RANK: Record<string, number> = { critical: 0, high: 1, medium: 2, low: 3 };

// chainAgentEligible reports whether the agent registry offers an agent to a
// conversational thread (the server applies the same rule).
export function chainAgentEligible(agent: Agent): boolean {
  return agent.enabled && (!agent.builtin || agent.role === "assistant");
}

// chainFindingKey is the stable identity used for selection and dedup; findings
// without a persisted row cannot start an analysis.
export function chainFindingKey(finding: Finding): string {
  return finding.finding_id ?? finding.id;
}

// canChainAnalyzeFinding mirrors the Retest action gate: a persisted, directly
// owned finding. Inherited rows are read-only and get neither action.
export function canChainAnalyzeFinding(finding: Finding): boolean {
  return Boolean(finding.finding_id && !finding.inherited);
}

// chainSpecialistOptions lists the agents that can join the analyst; the analyst
// itself is always the primary participant and is not selectable.
export function chainSpecialistOptions(agents: Agent[]): Agent[] {
  return agents.filter((agent) => agent.key !== CHAIN_ANALYST_KEY && chainAgentEligible(agent));
}

// defaultChainParticipants picks the analyst plus the best available specialist:
// the penetration-testing agent, then the finding-retest specialist, then any
// other conversational agent. The server applies the same preference when the
// request omits participants.
export function defaultChainParticipants(agents: Agent[]): string[] {
  const options = chainSpecialistOptions(agents);
  const preferred = ["pentest", "retester"].map((key) => options.find((agent) => agent.key === key)).find(Boolean);
  const specialist = preferred ?? options[0];
  return specialist ? [CHAIN_ANALYST_KEY, specialist.key] : [CHAIN_ANALYST_KEY];
}

// toggleChainParticipant adds or removes one specialist while keeping the
// analyst first and the thread within the A2A participant cap.
export function toggleChainParticipant(current: string[], key: string): string[] {
  if (key === CHAIN_ANALYST_KEY) return current;
  if (current.includes(key)) return current.filter((item) => item !== key);
  if (current.length >= MAX_CHAIN_PARTICIPANTS) return current;
  return [...current, key];
}

// chainFindingCandidates ranks the other existing findings for the picker:
// same task first, then severity, then newest. The source finding is excluded.
export function chainFindingCandidates(findings: Finding[], sourceId: string): Finding[] {
  const source = String(sourceId);
  const seen = new Set<string>([source]);
  const candidates: Finding[] = [];
  for (const finding of findings) {
    const key = chainFindingKey(finding);
    if (seen.has(key)) continue;
    seen.add(key);
    candidates.push(finding);
  }
  const sourceFinding = findings.find((finding) => chainFindingKey(finding) === source);
  return candidates.sort((left, right) => {
    if (sourceFinding?.task_id && left.task_id !== right.task_id && right.task_id === sourceFinding.task_id) return 1;
    if (sourceFinding?.task_id && left.task_id !== right.task_id && left.task_id === sourceFinding.task_id) return -1;
    const severity = (SEVERITY_RANK[left.severity] ?? 9) - (SEVERITY_RANK[right.severity] ?? 9);
    if (severity !== 0) return severity;
    return Date.parse(right.ts) - Date.parse(left.ts);
  });
}

export interface ChainAnalysisRequest {
  // Stable finding keys; production uses the numeric finding ID string, the
  // demo backend uses its own fixture keys.
  finding_ids: string[];
  notes: string;
  participants: string[];
}

// buildChainAnalysisRequest validates the confirmed dialog state. It returns an
// error instead of a body when anything is off, so nothing is submitted by
// accident (the dialog only calls it from its confirm handler).
export function buildChainAnalysisRequest(input: {
  findingId: string;
  relatedFindingIds: string[];
  participants: string[];
  notes: string;
}): { body?: ChainAnalysisRequest; error?: string } {
  const findingKey = input.findingId.trim();
  if (!findingKey) return { error: "invalid-finding" };
  const related: string[] = [];
  for (const raw of input.relatedFindingIds) {
    const id = raw.trim();
    if (!id) return { error: "invalid-related" };
    if (id === findingKey || related.includes(id)) continue;
    related.push(id);
  }
  if (related.length > MAX_CHAIN_RELATED_FINDINGS) return { error: "too-many-findings" };
  const participants: string[] = [];
  for (const key of input.participants) {
    if (key && !participants.includes(key)) participants.push(key);
  }
  if (!participants.includes(CHAIN_ANALYST_KEY)) return { error: "analyst-required" };
  if (participants.length < 2) return { error: "specialist-required" };
  if (participants.length > MAX_CHAIN_PARTICIPANTS) return { error: "too-many-participants" };
  const notes = input.notes.trim();
  if (Array.from(notes).length > 4000) return { error: "notes-too-long" };
  return { body: { finding_ids: related, notes, participants } };
}

// chainAnalysisSubmitAllowed gates the submit button: the dialog must be open,
// the user must have confirmed, and a valid request must be constructible. An
// unconfirmed dialog can never start a conversation.
export function chainAnalysisSubmitAllowed(input: {
  confirmed: boolean;
  submitting: boolean;
  findingId: string;
  relatedFindingIds: string[];
  participants: string[];
  notes: string;
}): boolean {
  if (!input.confirmed || input.submitting) return false;
  return Boolean(
    buildChainAnalysisRequest({
      findingId: input.findingId,
      relatedFindingIds: input.relatedFindingIds,
      participants: input.participants,
      notes: input.notes,
    }).body,
  );
}

// chainAnalysisState normalizes the stored state for display. A completed run
// without a saved conclusion is a failed output, never a success.
export function chainAnalysisState(
  analysis: ChainAnalysis | null,
): "none" | "pending" | "running" | "completed" | "failed" | "stopped" {
  if (!analysis) return "none";
  if (analysis.status === "completed" && !analysis.result) return "failed";
  return analysis.status;
}

export function chainAnalysisIsActive(analysis: ChainAnalysis | null): boolean {
  const state = chainAnalysisState(analysis);
  return state === "pending" || state === "running";
}

export interface ChainResultCounts {
  total: number;
  verified: number;
  potential: number;
  blocked: number;
}

export function chainResultCounts(result?: ChainAnalysisResult | null): ChainResultCounts {
  const counts: ChainResultCounts = { total: 0, verified: 0, potential: 0, blocked: 0 };
  for (const link of result?.links ?? []) {
    counts.total += 1;
    if (link.status === "verified" || link.status === "potential" || link.status === "blocked")
      counts[link.status] += 1;
  }
  return counts;
}

export type ChainBadgeTone = "default" | "secondary" | "destructive" | "outline";

export function chainLinkTone(status: ChainLinkStatus): ChainBadgeTone {
  if (status === "verified") return "default";
  if (status === "potential") return "secondary";
  return "outline";
}

// chainLinkSignature is the stable display key for one link.
export function chainLinkSignature(link: { from_finding_id: number; to_finding_id: number }): string {
  return `${link.from_finding_id}->${link.to_finding_id}`;
}

// chainAnalysisHref opens the linked A2A conversation; an analysis whose
// conversation was deleted has no destination.
export function chainAnalysisHref(analysis: ChainAnalysis | null): string | null {
  return analysis?.conversation_id ? `/chat?c=${analysis.conversation_id}` : null;
}

// chainReportPath returns the published report only for a completed analysis, so
// the panel never links to a partial report as if it were final.
export function chainReportPath(analysis: ChainAnalysis | null): string | null {
  if (!analysis || chainAnalysisState(analysis) !== "completed") return null;
  return analysis.result?.report_path?.trim() || null;
}

// chainFindingLabel is the picker/list label with the same fallbacks as the
// findings table.
export function chainFindingLabel(finding: Finding, fallback: string): string {
  const name = finding.name?.trim();
  if (name) return name;
  const vulnclass = finding.vulnclass?.trim();
  return vulnclass || fallback;
}

// chainAnalysisSignature changes when a polled analysis changes, so the chat
// panel can skip re-rendering an identical poll.
export function chainAnalysisSignature(analysis: ChainAnalysis | null): string {
  if (!analysis) return "";
  return [analysis.id, analysis.status, analysis.result ? "result" : "no-result", analysis.error].join(":");
}
