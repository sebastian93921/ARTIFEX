export function findingChatPrompt(findingId: string): string {
  const trimmed = findingId.trim();
  if (!trimmed) return "";
  return `Review finding #${trimmed}: summarize its severity, evidence and remediation. Do not start a retest or probe the target.`;
}
