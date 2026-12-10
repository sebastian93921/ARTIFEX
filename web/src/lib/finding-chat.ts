// A finding ID is a positive decimal row id; anything else (padded, signed,
// empty, or a task-node id) must not reach the chat prompt or the URL.
const FINDING_ID = /^[1-9]\d*$/;

// The prompt text lives in the i18n catalog under interface.m3009; the caller
// supplies the translator so this module stays framework-free.
export type FindingPromptTranslator = (params: Record<string, string | number>) => string;

const EN_PROMPT =
  "Review finding #{p0}: summarize its severity, evidence and remediation. Do not start a retest or probe the target.";

// Default translator keeps the lib usable outside the i18n runtime (tests, SSR)
// while the UI passes its real translate function.
const englishPrompt: FindingPromptTranslator = (params) =>
  EN_PROMPT.replace("{p0}", String(params.p0 ?? ""));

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

// findingChatHref is empty when the finding has no canonical row id, so the UI
// can hide the Chat action instead of linking to /chat?finding=.
export function findingChatHref(finding: { finding_id?: string; id?: string } | null): string {
  const id = stableFindingId(finding);
  return id ? `/chat?finding=${encodeURIComponent(id)}` : "";
}

// retranslateFindingDraft re-renders the prefill after the locale initializes on a
// hard load, but only while the draft is still exactly the untouched prefill.
export function retranslateFindingDraft(current: string, previousPrefill: string, nextPrefill: string): string {
  if (!nextPrefill) return current;
  return current === previousPrefill ? nextPrefill : current;
}

// findingChatPrompt only pre-fills the draft; nothing runs until Send. The text
// comes from the i18n catalog (interface.m3009), so a zh client drafts zh text.
export function findingChatPrompt(findingId: string, t: FindingPromptTranslator = englishPrompt): string {
  const id = normalizeFindingId(findingId);
  if (!id) return "";
  const text = t({ p0: id });
  return text.replace("{p0}", id);
}
