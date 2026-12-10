// A finding ID is a positive decimal row id; anything else (padded, signed,
// empty, or a task-node id) must not reach the chat prompt or the URL.
const FINDING_ID = /^[1-9]\d*$/;

export function normalizeFindingId(findingId?: string | null): string {
  const trimmed = (findingId ?? "").trim();
  return FINDING_ID.test(trimmed) ? trimmed : "";
}

// stableFindingId prefers the findings-table row id the detail API returns, so
// the Chat link always points at the row the page is showing.
export function stableFindingId(finding: { finding_id?: string; id?: string } | null): string {
  if (!finding) return "";
  return normalizeFindingId(finding.finding_id ?? finding.id ?? "");
}

export function findingChatPrompt(findingId: string): string {
  const id = normalizeFindingId(findingId);
  if (!id) return "";
  return `Review finding #${id}: summarize its severity, evidence and remediation. Do not start a retest or probe the target.`;
}
