// Chat page URL parameters. `finding` is a one-shot prefill: it is consumed and
// removed on the first read so later drafts in the same tab are never re-prefilled.
export function consumeFindingParam(search: string): { findingId: string; search: string } {
  const params = new URLSearchParams(search);
  if (!params.has("finding")) return { findingId: "", search };
  const findingId = params.get("finding") ?? "";
  params.delete("finding");
  const rest = params.toString();
  return { findingId, search: rest ? `?${rest}` : "" };
}

export function withoutChatParams(search: string, names: string[]): string {
  const params = new URLSearchParams(search);
  for (const name of names) params.delete(name);
  const rest = params.toString();
  return rest ? `?${rest}` : "";
}
